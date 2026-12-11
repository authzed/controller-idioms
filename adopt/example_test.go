package adopt_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/adopt"
	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// conv is how the widget controller marks the objects it manages. Its
// Secret watch selects on conv's managed label.
var conv = resource.Conventions{
	FieldManager:          "widget-controller",
	ManagedLabel:          "example.authzed.com/managed",
	OwnerAnnotationPrefix: "example.authzed.com/owned-by-",
}

var (
	// widgetKey holds the Widget a pass is for.
	widgetKey = ctxkey.New[types.NamespacedName]()
	// secretRef holds the Secret that Widget's spec references.
	secretRef = ctxkey.New[types.NamespacedName]()
	// credentials receives the adopted Secret.
	credentials = ctxkey.New[*corev1.Secret]()
)

// The Widget "web" references a Secret "creds" that a user created. The
// controller's Secret watch selects on its managed label, so it cannot see
// creds. Adopt puts conv's marks on creds: Visible applies the managed label
// and Own the Widget's owner annotation. Own also puts the Secret into the
// context, so the next step reads it as a *corev1.Secret. The watch then
// delivers creds, and the widget's filtered cache finds it.
func Example() {
	cluster := newCluster(userSecret("creds"))
	defer cluster.Close()

	creds := adopt.New(cluster.secrets, widgetKey, secretRef, credentials)

	_, cached := cluster.secrets.GetFromCache(secret("creds"))
	fmt.Println("in cache before:", cached)

	useCredentials := state.Do(func(ctx context.Context) context.Context {
		fmt.Println("username:", string(credentials.MustValue(ctx).Data["username"]))
		return ctx
	})

	web := ownerOf(widget.New("web"))
	cluster.runPass(web, "creds", state.Sequence(adopt.Adopt(creds), useCredentials))

	adopted := cluster.get("creds")
	fmt.Println("labels:", adopted.Labels)
	fmt.Println("annotations:", adopted.Annotations)

	cluster.sync()
	_, cached = cluster.secrets.GetFromCache(secret("creds"))
	fmt.Println("in cache after:", cached)

	// Output:
	// in cache before: false
	// username: web-app
	// labels: map[example.authzed.com/managed:true]
	// annotations: map[example.authzed.com/owned-by-web:owned]
	// in cache after: true
}

// When the referenced Secret does not exist, Visible ends the pass with
// queue.Done by default. An OnMissing hook may requeue instead, to look
// again later. ContinueIfMissing runs the next step without the Secret (for
// example, one that sets a condition). Own and Prune do nothing: nothing is
// adopted into the context, and no apply creates creds.
func ExampleVisible() {
	cluster := newCluster()
	defer cluster.Close()
	web := ownerOf(widget.New("web"))

	creds := adopt.New(cluster.secrets, widgetKey, secretRef, credentials)
	nextStep := state.Do(func(ctx context.Context) context.Context {
		_, adopted := credentials.Value(ctx)
		fmt.Println("next step runs, adopted:", adopted)
		return ctx
	})

	fmt.Println("-- missing")
	cluster.runPass(web, "creds", state.Sequence(adopt.Visible(creds), nextStep))

	fmt.Println("-- missing, OnMissing requeues")
	retry := adopt.New(cluster.secrets, widgetKey, secretRef, credentials).
		OnMissing(func(ctx context.Context, _ error) {
			queue.NewQueueOperationsCtx().RequeueAfter(ctx, time.Minute)
		})
	cluster.runPass(web, "creds", state.Sequence(adopt.Visible(retry), nextStep))

	fmt.Println("-- missing, ContinueIfMissing")
	cluster.runPass(web, "creds", state.Sequence(adopt.Adopt(creds, adopt.ContinueIfMissing()), nextStep))
	fmt.Println("creds written:", cluster.get("creds") != nil)

	// Output:
	// -- missing
	// queue: done
	// -- missing, OnMissing requeues
	// queue: requeue
	// -- missing, ContinueIfMissing
	// next step runs, adopted: false
	// creds written: false
}

// Two Widgets reference the same Secret. Visible labels it once, under the
// controller's field manager. Own writes each Widget's owner annotation
// under a field manager of that Widget's own, so neither apply removes the
// other's annotation.
func ExampleOwn() {
	cluster := newCluster(userSecret("creds"))
	defer cluster.Close()

	creds := adopt.New(cluster.secrets, widgetKey, secretRef, credentials)
	claim := state.Sequence(adopt.Visible(creds), adopt.Own(creds))

	cluster.runPass(ownerOf(widget.New("web")), "creds", claim)
	cluster.runPass(ownerOf(widget.New("api")), "creds", claim)

	shared := cluster.get("creds")
	fmt.Println("annotations:", keys(shared.Annotations))
	fmt.Println("managers:", managers(shared))

	// Output:
	// annotations: [example.authzed.com/owned-by-api example.authzed.com/owned-by-web]
	// managers: [widget-controller widget-controller-owner-default-api widget-controller-owner-default-web]
}

// Prune lets go of every Secret a Widget claimed other than the one it
// references now. Here web and api share creds, then each stops
// referencing it. While api still claims creds, Prune removes only web's
// annotation and keeps the managed label. When api lets go too, the label
// goes, and creds leaves the controller's watch.
func ExamplePrune() {
	cluster := newCluster(userSecret("creds"))
	defer cluster.Close()
	web, api := ownerOf(widget.New("web")), ownerOf(widget.New("api"))

	creds := adopt.New(cluster.secrets, widgetKey, secretRef, credentials)
	cluster.runPass(web, "creds", adopt.Adopt(creds))
	cluster.runPass(api, "creds", adopt.Adopt(creds))

	cluster.runPass(web, "", adopt.Prune(creds))
	fmt.Println("web lets go:", keys(cluster.get("creds").Annotations), cluster.get("creds").Labels)

	cluster.runPass(api, "", adopt.Prune(creds))
	fmt.Println("api lets go:", keys(cluster.get("creds").Annotations), cluster.get("creds").Labels)

	// Output:
	// web lets go: [example.authzed.com/owned-by-api] map[example.authzed.com/managed:true]
	// api lets go: [] map[]
}

var secretsGVR = corev1.SchemeGroupVersion.WithResource("secrets")

// cluster is a fake API server with a Secret Resource over the controller's
// cache: a watch filtered to conv's managed label, with conv's owner index
// installed, as a controller would build it.
type cluster struct {
	client  dynamic.Interface
	cache   *informers.Cache[*corev1.Secret]
	secrets *resource.Resource[*corev1.Secret, *applycorev1.SecretApplyConfiguration]
}

func newCluster(objs ...runtime.Object) *cluster {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	client := fake.NewClient(scheme, fake.WithObjects(objs...), fake.WithAPIServerSemantics())
	ownerIndex := resource.New[*corev1.Secret](conv, nil, client, secretsGVR, newSecret).OwnerIndex()
	cache := informers.NewSet().Watch[*corev1.Secret](informers.NewCluster(client), secretsGVR,
		informers.WithIndex(ownerIndex),
		informers.WithSelector(labels.SelectorFromSet(conv.ManagedLabels())),
	)
	cache.WaitForSync(context.Background())
	return &cluster{client: client, cache: cache, secrets: resource.New(conv, cache, client, secretsGVR, newSecret)}
}

func (c *cluster) Close() { c.cache.Close() }

// runPass is this example's test helper: it runs one pass against
// client/fake for owner, whose spec references the Secret named ref ("" for
// none), and prints what the pass asked of the queue. It first lets the cache
// catch up with the server, as the watch would before the next pass.
func (c *cluster) runPass(owner types.NamespacedName, ref string, step state.NewStep) {
	c.sync()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := queue.NewOperations(
		func() { fmt.Println("queue: done") },
		func(time.Duration) { fmt.Println("queue: requeue") },
		cancel,
	)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, q)
	ctx = secretRef.Set(widgetKey.Set(ctx, owner), types.NamespacedName{Namespace: owner.Namespace, Name: ref})
	state.Run(ctx, step)
}

// sync waits until the cache holds exactly the managed Secrets the server
// does, at the same resourceVersions.
func (c *cluster) sync() {
	_ = wait.PollUntilContextTimeout(context.Background(), time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		watched := labels.SelectorFromSet(conv.ManagedLabels())
		want := 0
		for _, s := range c.live() {
			if !watched.Matches(labels.Set(s.Labels)) {
				continue
			}
			want++
			cached, ok := c.cache.Get(s.Namespace, s.Name)
			if !ok || cached.ResourceVersion != s.ResourceVersion {
				return false, nil
			}
		}
		return len(c.cache.List(labels.Everything())) == want, nil
	})
}

// live lists the Secrets on the server.
func (c *cluster) live() []*corev1.Secret {
	list, err := c.client.Resource(secretsGVR).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		panic(err)
	}
	out := make([]*corev1.Secret, 0, len(list.Items))
	for _, u := range list.Items {
		s := &corev1.Secret{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, s); err != nil {
			panic(err)
		}
		out = append(out, s)
	}
	return out
}

// get reads a Secret in default from the server.
func (c *cluster) get(name string) *corev1.Secret {
	for _, s := range c.live() {
		if s.Namespace == "default" && s.Name == name {
			return s
		}
	}
	return nil
}

// newSecret is the patch constructor a Resource needs.
func newSecret(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
	return applycorev1.Secret(nn.Name, nn.Namespace)
}

// secret is the key of a Secret in the default namespace.
func secret(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: "default", Name: name}
}

// ownerOf is the key of a Widget in the default namespace.
func ownerOf(w *widget.Widget) types.NamespacedName {
	return types.NamespacedName{Namespace: "default", Name: w.Name}
}

// userSecret is a Secret a user created in default: no labels, no owners.
func userSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		StringData: map[string]string{"username": "web-app"},
	}
}

// managers returns the sorted field managers of the widget controller that
// have written to obj.
func managers(obj metav1.Object) []string {
	var out []string
	for _, entry := range obj.GetManagedFields() {
		if strings.HasPrefix(entry.Manager, conv.FieldManager) {
			out = append(out, entry.Manager)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// keys returns m's keys, sorted.
func keys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}
