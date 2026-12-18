package component_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	clienttesting "k8s.io/client-go/testing"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// conv is how the widget controller marks the objects it manages.
var conv = resource.Conventions{
	FieldManager:          "widget-controller",
	ManagedLabel:          "example.authzed.com/managed",
	OwnerAnnotationPrefix: "example.authzed.com/owned-by-",
}

// widgetKey holds the Widget a pass is for.
var widgetKey = ctxkey.New[types.NamespacedName]()

// A Widget owns a ConfigMap of settings. Managed describes that ConfigMap:
// which Resource it is, whose it is, and how to build it. Build puts on the
// Resource's managed label and owner annotation, so the owner index finds the
// ConfigMap again on the next pass. Ensure applies it, stamped with a hash of
// what Build returned. The second pass builds the
// same ConfigMap, finds that hash already on it, and writes nothing.
func Example() {
	cluster := newCluster()
	defer cluster.Close()

	settings := component.NewManaged(cluster.configMaps, widgetKey, "example.authzed.com/settings-hash",
		func(ctx context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			web := widgetKey.MustValue(ctx)
			marks := cluster.configMaps.Conventions()
			return applycorev1.ConfigMap(web.Name+"-settings", web.Namespace).
				WithLabels(marks.ManagedLabels()).
				WithAnnotations(map[string]string{marks.OwnerAnnotationKey(web): "owned"}).
				WithData(map[string]string{"mode": "fast"}), nil
		})

	web := ownerOf(widget.New("web"))
	cluster.runPass(web, settings.Ensure())
	fmt.Println("applies:", cluster.applies())
	cluster.runPass(web, settings.Ensure())
	fmt.Println("applies:", cluster.applies())

	applied := cluster.get("web-settings")
	fmt.Println("labels:", applied.Labels)
	fmt.Println("annotations:", keys(applied.Annotations))

	// Output:
	// applies: 1
	// applies: 1
	// labels: map[example.authzed.com/managed:true]
	// annotations: [example.authzed.com/owned-by-web example.authzed.com/settings-hash]
}

// When the Widget's spec changes, Build returns a different ConfigMap. Its
// hash no longer matches the one on the cluster's copy, so Ensure applies it.
func ExampleManaged_Ensure_specChange() {
	cluster := newCluster()
	defer cluster.Close()
	web := ownerOf(widget.New("web"))

	cluster.runPass(web, settingsFor(cluster, "fast").Ensure())
	cluster.runPass(web, settingsFor(cluster, "slow").Ensure())

	fmt.Println("applies:", cluster.applies())
	fmt.Println("mode:", cluster.get("web-settings").Data["mode"])

	// Output:
	// applies: 2
	// mode: slow
}

// An older release named the Widget's ConfigMap differently, and that copy
// is still on the cluster. The first pass applies the new one. The next pass
// finds exactly one ConfigMap matching what Build returns, and deletes every
// other ConfigMap the Widget owns.
func ExampleManaged_Ensure_extraMatch() {
	cluster := newCluster(ownedBy("web", "settings", "web-config"))
	defer cluster.Close()
	web := ownerOf(widget.New("web"))
	settings := settingsFor(cluster, "fast")

	cluster.runPass(web, settings.Ensure())
	fmt.Println("after pass 1:", cluster.names())
	cluster.runPass(web, settings.Ensure())
	fmt.Println("after pass 2:", cluster.names())

	// Output:
	// after pass 1: [default/web-config default/web-settings]
	// after pass 2: [default/web-settings]
}

// When the Widget is being deleted, Teardown deletes what it owns, here with
// background propagation. It requeues rather than continuing, since a delete
// is only a request. Once nothing owned is left, it runs the next step: the
// one that would remove the Widget's finalizer.
func ExampleManaged_Teardown() {
	cluster := newCluster(ownedBy("web", "settings", "web-settings"))
	defer cluster.Close()
	web := ownerOf(widget.New("web"))

	settings := settingsFor(cluster, "fast").
		WithDeleteOptions(resource.WithPropagation(metav1.DeletePropagationBackground))
	teardown := state.Sequence(settings.Teardown(), state.Do(func(ctx context.Context) context.Context {
		fmt.Println("nothing owned left: remove the finalizer")
		return ctx
	}))

	cluster.runPass(web, teardown)
	fmt.Println("deleted:", cluster.deletes())
	cluster.runPass(web, teardown)

	// Output:
	// queue: requeue
	// deleted: [web-settings (Background)]
	// nothing owned left: remove the finalizer
}

// Load reads the Managed's objects into the context for the steps after it,
// without building or writing anything. List returns the same objects to
// code outside a pass.
//
// The Widget also owns web-tls, which another Managed over the same Resource
// manages. Each Managed selects on its own component label, which its Build
// sets. Without that Selector, settings would take web-tls for its own, and
// its Ensure would delete it.
func ExampleManaged_Load() {
	cluster := newCluster(
		ownedBy("web", "settings", "web-settings"),
		ownedBy("web", "tls", "web-tls"),
		ownedBy("api", "settings", "api-settings"),
	)
	defer cluster.Close()
	web := ownerOf(widget.New("web"))

	settings := settingsFor(cluster, "fast").WithSelector(func(context.Context) labels.Selector {
		return labels.SelectorFromSet(map[string]string{componentLabel: "settings"})
	})

	owned := ctxkey.New[[]*corev1.ConfigMap]()
	cluster.runPass(web, state.Sequence(settings.Load(owned), state.Do(func(ctx context.Context) context.Context {
		fmt.Println("loaded:", names(owned.MustValue(ctx)))
		return ctx
	})))
	listed, _ := settings.List(widgetKey.Set(context.Background(), web))
	fmt.Println("listed:", names(listed))
	fmt.Println("applies:", cluster.applies())

	// Output:
	// loaded: [default/web-settings]
	// listed: [default/web-settings]
	// applies: 0
}

// Discard deletes what a Widget owns and runs the next step in the same
// pass, for an object the Widget no longer wants (here, after its spec
// turned the settings off). Teardown is for the deletion path instead.
func ExampleManaged_Discard() {
	cluster := newCluster(ownedBy("web", "settings", "web-settings"), ownedBy("api", "settings", "api-settings"))
	defer cluster.Close()
	web := ownerOf(widget.New("web"))

	cluster.runPass(web, settingsFor(cluster, "fast").Discard())
	fmt.Println("left:", cluster.names())

	// Output:
	// left: [default/api-settings]
}

// componentLabel tells apart the ConfigMaps a Widget owns, one value per
// Managed.
const componentLabel = "example.authzed.com/component"

// settingsFor is the Managed from Example, building a ConfigMap whose mode
// is mode. Its Build also sets componentLabel, which ExampleManaged_Load
// selects on.
func settingsFor(c *cluster, mode string) *component.Managed[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration] {
	return component.NewManaged(c.configMaps, widgetKey, "example.authzed.com/settings-hash",
		func(ctx context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			web := widgetKey.MustValue(ctx)
			marks := c.configMaps.Conventions()
			return applycorev1.ConfigMap(web.Name+"-settings", web.Namespace).
				WithLabels(marks.ManagedLabels()).
				WithLabels(map[string]string{componentLabel: "settings"}).
				WithAnnotations(map[string]string{marks.OwnerAnnotationKey(web): "owned"}).
				WithData(map[string]string{"mode": mode}), nil
		})
}

var configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

// cluster is a fake API server with a ConfigMap Resource over a cache that
// has conv's owner index installed, as a controller would build it.
type cluster struct {
	client     dynamic.Interface
	cache      *informers.Cache[*corev1.ConfigMap]
	configMaps *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]
}

func newCluster(objs ...runtime.Object) *cluster {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	client := fake.NewClient(scheme, fake.WithObjects(objs...), fake.WithAPIServerSemantics())
	ownerIndex := resource.New[*corev1.ConfigMap](conv, nil, client, configMapsGVR, newConfigMap).OwnerIndex()
	cache := informers.NewSet().Watch[*corev1.ConfigMap](informers.NewCluster(client), configMapsGVR, informers.WithIndex(ownerIndex))
	cache.WaitForSync(context.Background())
	return &cluster{client: client, cache: cache, configMaps: resource.New(conv, cache, client, configMapsGVR, newConfigMap)}
}

func (c *cluster) Close() { c.cache.Close() }

// runPass is this example's test helper: it runs one pass for owner against
// client/fake and prints what the pass asked of the queue (here, a
// requeue). It first lets the cache catch up with the server, as the watch
// would before the next pass.
func (c *cluster) runPass(owner types.NamespacedName, step state.NewStep) {
	c.catchUp()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := queue.NewOperations(func() {}, func(time.Duration) { fmt.Println("queue: requeue") }, cancel)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, q)
	state.Run(widgetKey.Set(ctx, owner), step)
}

// catchUp waits until the cache holds exactly the ConfigMaps the server
// does, at the same resourceVersions.
func (c *cluster) catchUp() {
	_ = wait.PollUntilContextTimeout(context.Background(), time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		live := c.live()
		if len(c.cache.List(labels.Everything())) != len(live) {
			return false, nil
		}
		for _, cm := range live {
			cached, ok := c.cache.Get(cm.Namespace, cm.Name)
			if !ok || cached.ResourceVersion != cm.ResourceVersion {
				return false, nil
			}
		}
		return true, nil
	})
}

// live lists the ConfigMaps on the server.
func (c *cluster) live() []*corev1.ConfigMap {
	list, err := c.client.Resource(configMapsGVR).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		panic(err)
	}
	out := make([]*corev1.ConfigMap, 0, len(list.Items))
	for _, u := range list.Items {
		cm := &corev1.ConfigMap{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, cm); err != nil {
			panic(err)
		}
		out = append(out, cm)
	}
	return out
}

// get reads a ConfigMap in default from the server.
func (c *cluster) get(name string) *corev1.ConfigMap {
	for _, cm := range c.live() {
		if cm.Namespace == "default" && cm.Name == name {
			return cm
		}
	}
	return nil
}

// names is the sorted namespace/name of every ConfigMap on the server.
func (c *cluster) names() []string { return names(c.live()) }

// applies counts the server-side applies the fake client has served.
func (c *cluster) applies() int {
	n := 0
	for _, action := range c.client.(fakeClient).Actions() {
		if patch, ok := action.(clienttesting.PatchAction); ok && patch.GetPatchType() == types.ApplyPatchType {
			n++
		}
	}
	return n
}

// deletes lists each delete the fake client has served, with its
// propagation policy.
func (c *cluster) deletes() []string {
	var out []string
	for _, action := range c.client.(fakeClient).Actions() {
		if del, ok := action.(clienttesting.DeleteAction); ok {
			policy := "default"
			if p := del.GetDeleteOptions().PropagationPolicy; p != nil {
				policy = string(*p)
			}
			out = append(out, fmt.Sprintf("%s (%s)", del.GetName(), policy))
		}
	}
	return out
}

// fakeClient is the part of the fake client that records what it served.
type fakeClient interface {
	Actions() []clienttesting.Action
}

// newConfigMap is the patch constructor a Resource needs.
func newConfigMap(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
	return applycorev1.ConfigMap(nn.Name, nn.Namespace)
}

// ownerOf is the key of a Widget in the default namespace.
func ownerOf(w *widget.Widget) types.NamespacedName {
	return types.NamespacedName{Namespace: "default", Name: w.Name}
}

// ownedBy is a managed ConfigMap in default, owned by the Widget named owner
// and labelled as the given component.
func ownedBy(owner, component, name string) *corev1.ConfigMap {
	marks := conv.ManagedLabels()
	marks[componentLabel] = component
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "default",
			Name:        name,
			Labels:      marks,
			Annotations: map[string]string{conv.OwnerAnnotationKey(ownerOf(widget.New(owner))): "owned"},
		},
	}
}

// names returns the sorted namespace/name of each object.
func names(objs []*corev1.ConfigMap) []string {
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		out = append(out, o.Namespace+"/"+o.Name)
	}
	slices.Sort(out)
	return out
}

// keys returns m's keys, sorted.
func keys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}
