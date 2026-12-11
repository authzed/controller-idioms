package graph_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/adopt"
	"github.com/authzed/controller-idioms/client"
	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/finalizer"
	"github.com/authzed/controller-idioms/graph"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/pause"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/status"
)

// conv is how the widget controller marks the objects it manages. Its
// ConfigMap and Secret watches select on conv's managed label.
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

// The Widget "web" owns a settings ConfigMap and references a Secret
// "creds" that a user created. The Graph lists both once. Steps adopts
// creds and creates web-settings. WireRequeue routes an event on either
// back to web, through the same owner index the steps use to find them, so
// a hand edit to either queues web. Like any informer handler, it first
// replays what the caches already hold.
func Example() {
	cluster := newCluster(userSecret("creds"))
	defer cluster.Close()

	settings := component.NewManaged(cluster.configMaps, widgetKey, "example.authzed.com/settings-hash", buildSettings)
	creds := adopt.New(cluster.secrets, widgetKey, secretRef, credentials)
	g := graph.Define(graph.Owns(settings), graph.References(creds))

	web := ownerOf(widget.New("web"))
	cluster.runPass(web, "creds", g.Steps())
	fmt.Println("web-settings:", cluster.configMap("web-settings").Data)
	fmt.Println("creds owners:", keys(cluster.secret("creds").Annotations))

	cluster.sync()
	queued := make(chan types.NamespacedName, 8)
	if err := g.WireRequeue(func(nn types.NamespacedName) { queued <- nn }); err != nil {
		fmt.Println(err)
		return
	}
	<-queued // the handlers first replay what the caches hold: web-settings and creds
	<-queued

	cluster.edit(configMapsGVR, "web-settings", `{"data":{"mode":"slow"}}`)
	fmt.Println("web-settings edited, queued:", <-queued)

	cluster.edit(secretsGVR, "creds", `{"metadata":{"labels":{"team":"payments"}}}`)
	fmt.Println("creds edited, queued:", <-queued)

	// Output:
	// web-settings: map[mode:fast]
	// creds owners: [example.authzed.com/owned-by-web]
	// web-settings edited, queued: default/web
	// creds edited, queued: default/web
}

// A whole pass of the widget controller, top to bottom. It reads the Widget,
// stops if a user paused it, keeps a finalizer on it, adopts creds and
// creates web-settings through the Graph, and reports Ready.
//
// Pause and the finalizer steps write the Widget themselves, so they run
// before Batched: SetFinalizer stores the Widget its write returned, and
// Batched starts from that one. Batched writes the status once, at the end,
// with an UpdateStatus the fake API server checks the resourceVersion of.
// A second pass finds nothing to write.
func Example_pass() {
	web := widget.New("web")
	web.Namespace = "default"
	cluster := newCluster(userSecret("creds"), web)
	defer cluster.Close()
	cleanup := finalizer.New[*widget.Widget](cluster.client, widget.GVR, widget.GVK, "example.authzed.com/cleanup")
	g := widgetGraph(cluster)

	pass := state.Sequence(
		state.Do(cluster.getWidget),
		pause.Pause("example.authzed.com/paused", widgetObject, cluster.updateStatus),
		finalizer.SetFinalizer(widgetObject, cleanup.Add),
		finalizer.Finalize(widgetObject, cleanup.Remove, state.Do(deleteBackups)),
		widgetStatus.Batched(cluster.updateStatus,
			g.Steps(),
			state.Do(markReady),
			queue.Done,
		),
	)

	// "creds" is the Secret web's spec names, which the Graph adopts.
	cluster.runPass(ownerOf(web), "creds", pass)
	fmt.Println("finalizers:", cluster.widget("web").Finalizers)
	fmt.Println("web-settings:", cluster.configMap("web-settings").Data)
	fmt.Println("creds owners:", keys(cluster.secret("creds").Annotations))

	fmt.Println("== second pass")
	cluster.runPass(ownerOf(web), "creds", pass)

	// Output:
	// status written: Ready=True
	// finalizers: [example.authzed.com/cleanup]
	// web-settings: map[mode:fast]
	// creds owners: [example.authzed.com/owned-by-web]
	// == second pass
}

var (
	// widgetObject holds the Widget a pass reconciles, read from the server,
	// and widgetStatus is its status.
	widgetObject = ctxkey.New[*widget.Widget]()
	widgetStatus = status.Of(widgetObject)
)

// widgetGraph is the Graph of Example: the Widget owns its settings
// ConfigMap and references the Secret its spec names.
func widgetGraph(c *cluster) *graph.Graph {
	return graph.Define(
		graph.Owns(component.NewManaged(c.configMaps, widgetKey, "example.authzed.com/settings-hash", buildSettings)),
		graph.References(adopt.New(c.secrets, widgetKey, secretRef, credentials)),
	)
}

// getWidget reads the Widget the pass is for, as an informer would hand it
// to the controller.
func (c *cluster) getWidget(ctx context.Context) context.Context {
	return widgetObject.Set(ctx, c.widget(widgetKey.MustValue(ctx).Name))
}

// widget reads a Widget in default from the server.
func (c *cluster) widget(name string) *widget.Widget {
	w, err := client.For[*widget.Widget](c.client, widget.GVR).Get(context.Background(), "default", name, metav1.GetOptions{})
	if err != nil {
		panic(err)
	}
	return w
}

func deleteBackups(ctx context.Context) context.Context {
	fmt.Println("deleting backups")
	return ctx
}

func markReady(ctx context.Context) context.Context {
	widgetStatus.Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available"})
	return ctx
}

// updateStatus writes w's status with UpdateStatus and prints the
// conditions it wrote. The write sends w's resourceVersion, so the fake API
// server answers a stale one with a Conflict, as a real one would. It
// updates w to the stored object, so a step after it sees the new
// resourceVersion.
func (c *cluster) updateStatus(ctx context.Context, w *widget.Widget) error {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(w)
	if err != nil {
		return err
	}
	stored, err := c.client.Resource(widget.GVR).Namespace(w.Namespace).UpdateStatus(ctx, &unstructured.Unstructured{Object: u}, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(stored.Object, w); err != nil {
		return err
	}
	out := make([]string, 0, len(w.Status.Conditions))
	for _, c := range w.Status.Conditions {
		out = append(out, c.Type+"="+string(c.Status))
	}
	fmt.Println("status written:", strings.Join(out, " "))
	return nil
}

// The same Graph, built through a Builder: it makes each kind's cache,
// with conv's owner index installed, and the Resource over it, from only a
// GroupVersionResource and a patch constructor. Steps is Adopt then
// EnsureOwned; a pass that needs a step between the two runs them apart.
func ExampleNewBuilder() {
	cluster := newCluster(userSecret("creds"))
	defer cluster.Close()

	b := graph.NewBuilder(cluster.set, cluster.kube, cluster.client, conv)
	configMaps := b.Resource[*corev1.ConfigMap](configMapsGVR, newConfigMap)
	secrets := b.Resource[*corev1.Secret](secretsGVR, newSecret)
	g := graph.Define(
		graph.Owns(component.NewManaged(configMaps, widgetKey, "example.authzed.com/settings-hash", buildSettings)),
		graph.References(adopt.New(secrets, widgetKey, secretRef, credentials)),
	)

	useCredentials := state.Do(func(ctx context.Context) context.Context {
		fmt.Println("username:", string(credentials.MustValue(ctx).Data["username"]))
		return ctx
	})

	web := ownerOf(widget.New("web"))
	cluster.runPass(web, "creds", state.Sequence(g.Adopt(), useCredentials, g.EnsureOwned()))
	fmt.Println("web-settings:", cluster.configMap("web-settings").Data)
	fmt.Println("creds owners:", keys(cluster.secret("creds").Annotations))

	// Output:
	// username: web-app
	// web-settings: map[mode:fast]
	// creds owners: [example.authzed.com/owned-by-web]
}

// A user attaches their own ConfigMap to a Widget with a label, not an
// owner annotation. The controller neither creates nor adopts it, so the
// Graph only Watches it, and RouteBy routes its events by that label
// instead of by the owner index. A ConfigMap without the label routes
// nowhere.
func ExampleRouteBy() {
	cluster := newCluster()
	defer cluster.Close()

	dashboards := graph.NewBuilder(cluster.set, cluster.kube, cluster.client, conv).
		Resource[*corev1.ConfigMap](configMapsGVR, newConfigMap)
	g := graph.Define(graph.Watches(dashboards))

	byWidgetLabel := graph.RouteBy(func(obj metav1.Object) []string {
		name, ok := obj.GetLabels()["example.authzed.com/widget"]
		if !ok {
			return nil
		}
		return []string{obj.GetNamespace() + "/" + name}
	})
	queued := make(chan types.NamespacedName, 8)
	if err := g.WireRequeue(func(nn types.NamespacedName) { queued <- nn }, byWidgetLabel); err != nil {
		fmt.Println(err)
		return
	}

	cluster.create(configMapsGVR, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default",
		Name:      "team-dashboard",
		Labels:    map[string]string{"example.authzed.com/widget": "web"},
	}})
	fmt.Println("queued:", <-queued)

	// Output:
	// queued: default/web
}

// An older release of the controller marked Secrets with its own owner
// annotations. Shared builds one Secret cache that carries both owner
// indexes, and one Resource per Conventions over it. WireRequeue registers
// one handler on that cache, so a Secret that names web under both
// Conventions queues web once.
func ExampleBuilder_Shared() {
	cluster := newCluster()
	defer cluster.Close()

	legacy := resource.Conventions{
		FieldManager:          "widget-operator",
		ManagedLabel:          "example.authzed.com/managed",
		OwnerAnnotationPrefix: "widget-operator.example.com/owner-",
	}
	secrets := graph.NewBuilder(cluster.set, cluster.kube, cluster.client, conv).
		Shared[*corev1.Secret](secretsGVR, newSecret, conv, legacy)
	g := graph.Define(graph.Watches(secrets[0]), graph.Watches(secrets[1]))

	queued := make(chan types.NamespacedName, 8)
	if err := g.WireRequeue(func(nn types.NamespacedName) { queued <- nn }); err != nil {
		fmt.Println(err)
		return
	}

	web, api := ownerOf(widget.New("web")), ownerOf(widget.New("api"))
	cluster.create(secretsGVR, ownedSecret("web-tls", conv.OwnerAnnotationKey(web), legacy.OwnerAnnotationKey(web)))
	cluster.create(secretsGVR, ownedSecret("api-tls", legacy.OwnerAnnotationKey(api)))
	fmt.Println("queued:", <-queued, <-queued)

	// Output:
	// queued: default/web default/api
}

var (
	configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")
	secretsGVR    = corev1.SchemeGroupVersion.WithResource("secrets")
)

// buildSettings builds the settings ConfigMap of the Widget in the context,
// with conv's managed label and owner annotation, so the owner index finds
// it again.
func buildSettings(ctx context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
	owner := widgetKey.MustValue(ctx)
	return applycorev1.ConfigMap(owner.Name+"-settings", owner.Namespace).
		WithLabels(conv.ManagedLabels()).
		WithAnnotations(map[string]string{conv.OwnerAnnotationKey(owner): adopt.Owned}).
		WithData(map[string]string{"mode": "fast"}), nil
}

// cluster is a fake API server with the widget controller's caches: a
// ConfigMap and a Secret watch, each filtered to conv's managed label with
// conv's owner index installed, and a Resource over each.
type cluster struct {
	client     dynamic.Interface
	kube       *informers.Cluster
	set        *informers.Set
	configMaps *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]
	secrets    *resource.Resource[*corev1.Secret, *applycorev1.SecretApplyConfiguration]
}

func newCluster(objs ...runtime.Object) *cluster {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := widget.AddToScheme(scheme); err != nil {
		panic(err)
	}
	client := fake.NewClient(scheme, fake.WithObjects(objs...), fake.WithAPIServerSemantics())
	c := &cluster{client: client, kube: informers.NewCluster(client), set: informers.NewSet()}
	c.configMaps = managedResource[*corev1.ConfigMap](c, configMapsGVR, newConfigMap)
	c.secrets = managedResource[*corev1.Secret](c, secretsGVR, newSecret)
	c.sync()
	return c
}

// managedResource watches gvr filtered to conv's managed label, with conv's
// owner index, and returns the Resource over that cache.
func managedResource[K informers.Object, A resource.Adoptable[A]](c *cluster, gvr schema.GroupVersionResource, newPatch func(types.NamespacedName) A) *resource.Resource[K, A] {
	ownerIndex := resource.New[K](conv, nil, c.client, gvr, newPatch).OwnerIndex()
	cache := c.set.Watch[K](c.kube, gvr,
		informers.WithIndex(ownerIndex),
		informers.WithSelector(labels.SelectorFromSet(conv.ManagedLabels())),
	)
	return resource.New(conv, cache, c.client, gvr, newPatch)
}

func (c *cluster) Close() { c.set.Close() }

// runPass is this example's test helper: it runs one pass against
// client/fake for owner, whose spec references the Secret named ref, and
// prints what the pass asked of the queue. It first lets the caches catch
// up with the server, as the watch would before the next pass.
func (c *cluster) runPass(owner types.NamespacedName, ref string, step state.NewStep) {
	c.sync()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := queue.NewOperations(func() {}, func(time.Duration) { fmt.Println("queue: requeue") }, cancel)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, q)
	ctx = secretRef.Set(widgetKey.Set(ctx, owner), types.NamespacedName{Namespace: owner.Namespace, Name: ref})
	state.Run(ctx, step)
	if err := q.Error(); err != nil {
		fmt.Println("queue error:", err)
	}
}

// sync waits until every watch has listed, and the managed ConfigMap and
// Secret caches hold exactly the managed objects the server does, at the
// same resourceVersions.
func (c *cluster) sync() {
	_ = wait.PollUntilContextTimeout(context.Background(), time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		for _, w := range c.set.Watches() {
			if !w.Synced {
				return false, nil
			}
		}
		return caughtUp(c, c.configMaps.Cache(), configMapsGVR) && caughtUp(c, c.secrets.Cache(), secretsGVR), nil
	})
}

// caughtUp reports whether cache holds exactly the server's managed objects
// of gvr, at the same resourceVersions.
func caughtUp[K informers.Object](c *cluster, cache *informers.Cache[K], gvr schema.GroupVersionResource) bool {
	managed := labels.SelectorFromSet(conv.ManagedLabels())
	want := 0
	for _, u := range c.list(gvr) {
		if !managed.Matches(labels.Set(u.GetLabels())) {
			continue
		}
		want++
		cached, ok := cache.Get(u.GetNamespace(), u.GetName())
		if !ok || cached.GetResourceVersion() != u.GetResourceVersion() {
			return false
		}
	}
	return len(cache.List(labels.Everything())) == want
}

// list lists the objects of gvr on the server.
func (c *cluster) list(gvr schema.GroupVersionResource) []unstructured.Unstructured {
	list, err := c.client.Resource(gvr).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		panic(err)
	}
	return list.Items
}

// configMap reads a ConfigMap in default from the server.
func (c *cluster) configMap(name string) *corev1.ConfigMap {
	out := &corev1.ConfigMap{}
	c.get(configMapsGVR, name, out)
	return out
}

// secret reads a Secret in default from the server.
func (c *cluster) secret(name string) *corev1.Secret {
	out := &corev1.Secret{}
	c.get(secretsGVR, name, out)
	return out
}

func (c *cluster) get(gvr schema.GroupVersionResource, name string, into any) {
	u, err := c.client.Resource(gvr).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		panic(err)
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, into); err != nil {
		panic(err)
	}
}

// create creates obj on the server, as a user would, once every watch has
// listed, so the watches see it as a change rather than in their first list.
func (c *cluster) create(gvr schema.GroupVersionResource, obj metav1.Object) {
	c.sync()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(err)
	}
	if _, err := c.client.Resource(gvr).Namespace(obj.GetNamespace()).Create(context.Background(), &unstructured.Unstructured{Object: u}, metav1.CreateOptions{}); err != nil {
		panic(err)
	}
}

// edit merge-patches an object in default, as kubectl edit would.
func (c *cluster) edit(gvr schema.GroupVersionResource, name, patch string) {
	if _, err := c.client.Resource(gvr).Namespace("default").Patch(context.Background(), name, types.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		panic(err)
	}
}

// newConfigMap and newSecret are the patch constructors a Resource needs.
func newConfigMap(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
	return applycorev1.ConfigMap(nn.Name, nn.Namespace)
}

func newSecret(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
	return applycorev1.Secret(nn.Name, nn.Namespace)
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

// ownedSecret is a Secret in default with each of the given owner
// annotations.
func ownedSecret(name string, ownerAnnotations ...string) *corev1.Secret {
	annotations := make(map[string]string, len(ownerAnnotations))
	for _, key := range ownerAnnotations {
		annotations[key] = adopt.Owned
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, Annotations: annotations}}
}

// keys returns m's keys, sorted.
func keys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}
