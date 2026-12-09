package resource_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

var configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

// conv is how the widget controller marks the objects it manages. It is
// declared once, and every apply, selector and owner index below reads it.
var conv = resource.Conventions{
	FieldManager:          "widget-controller",
	ManagedLabel:          "example.authzed.com/managed",
	OwnerAnnotationPrefix: "example.authzed.com/owned-by-",
}

// owned is the value of an owner annotation.
const owned = "owned"

// The Widget "web" owns a ConfigMap. The patch asks the Resource's
// Conventions for its labels, owner annotation and field manager, so no
// string is written twice. What the apply wrote is what the watch selects
// and what the Resource's owner index reads.
func Example() {
	ctx := context.Background()
	configMaps := resource.New[*corev1.ConfigMap](conv, nil, fakeClient(), configMapsGVR, newConfigMap)
	marks := configMaps.Conventions()

	web := ownerOf(widget.New("web"))
	nn := types.NamespacedName{Namespace: "default", Name: "web-settings"}
	patch := configMaps.NewPatch(nn).
		WithLabels(marks.ManagedLabels()).
		WithAnnotations(map[string]string{marks.OwnerAnnotationKey(web): owned}).
		WithData(map[string]string{"mode": "fast"})

	applied, err := configMaps.Apply(ctx, nn, patch, marks.FieldManager, true)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("labels:", applied.Labels)
	fmt.Println("annotations:", applied.Annotations)

	watch := labels.SelectorFromSet(marks.ManagedLabels())
	fmt.Println("watched:", watch.Matches(labels.Set(applied.Labels)))
	fmt.Println("indexed under:", configMaps.OwnerIndex().Fn(applied))

	// Output:
	// labels: map[example.authzed.com/managed:true]
	// annotations: map[example.authzed.com/owned-by-web:owned]
	// watched: true
	// indexed under: [default/web]
}

// OwnerIndex only reads conv, so a Resource without a cache can hand it to
// the Watch that builds the cache. ByOwnerIndex then finds every object an
// owner has, without listing the rest.
func ExampleResource_ByOwnerIndex() {
	cluster := fakeClient(
		ownedBy("web", "web-settings"),
		ownedBy("web", "web-tls"),
		ownedBy("api", "api-settings"),
	)

	ownerIndex := resource.New[*corev1.ConfigMap](conv, nil, cluster, configMapsGVR, newConfigMap).OwnerIndex()
	cache := informers.NewSet().Watch[*corev1.ConfigMap](informers.NewCluster(cluster), configMapsGVR,
		informers.WithIndex(ownerIndex),
		informers.WithSelector(labels.SelectorFromSet(conv.ManagedLabels())),
	)
	defer cache.Close()
	if !cache.WaitForSync(context.Background()) {
		return
	}

	configMaps := resource.New(conv, cache, cluster, configMapsGVR, newConfigMap)
	owned, err := configMaps.ByOwnerIndex("default/web")
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(names(owned))

	// Output:
	// [default/web-settings default/web-tls]
}

var (
	settingsName = ctxkey.New[types.NamespacedName]()
	settings     = ctxkey.New[*corev1.ConfigMap]()
)

// Fetch reads an object from the cache into the context for the steps after
// it. When the object is missing, the pass ends with queue.Done: the watch
// on that object brings the owner back when it arrives. RequeueIfMissing
// polls instead, and ContinueIfMissing runs the next step without it.
func ExampleFetch() {
	configMaps := watchConfigMaps(ownedBy("web", "web-settings"))
	defer configMaps.Cache().Close()

	useSettings := state.Do(func(ctx context.Context) context.Context {
		_, ok := settings.Value(ctx)
		fmt.Println("next step, found:", ok)
		return ctx
	})
	fetch := func(name string, opts ...resource.FetchOption) {
		run(types.NamespacedName{Namespace: "default", Name: name}, state.Sequence(
			resource.Fetch(configMaps, settingsName, settings, opts...),
			useSettings,
			queue.Done,
		))
	}

	fmt.Println("-- cached")
	fetch("web-settings")
	fmt.Println("-- missing")
	fetch("api-settings")
	fmt.Println("-- missing, RequeueIfMissing")
	fetch("api-settings", resource.RequeueIfMissing())
	fmt.Println("-- missing, ContinueIfMissing")
	fetch("api-settings", resource.ContinueIfMissing())

	// Output:
	// -- cached
	// next step, found: true
	// queue: done
	// -- missing
	// queue: done
	// -- missing, RequeueIfMissing
	// queue: requeue
	// -- missing, ContinueIfMissing
	// next step, found: false
	// queue: done
}

// Delete removes an object, here with foreground propagation so its own
// dependents go first. Exists then makes a live check, past any cache.
func ExampleResource_Delete() {
	ctx := context.Background()
	configMaps := resource.New[*corev1.ConfigMap](conv, nil, fakeClient(ownedBy("web", "web-settings")), configMapsGVR, newConfigMap)
	nn := types.NamespacedName{Namespace: "default", Name: "web-settings"}

	fmt.Println("exists before:", configMaps.Exists(ctx, nn) == nil)
	if err := configMaps.Delete(ctx, nn, resource.WithPropagation(metav1.DeletePropagationForeground)); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("not found after:", apierrors.IsNotFound(configMaps.Exists(ctx, nn)))

	// Output:
	// exists before: true
	// not found after: true
}

// A cache built by older code may already index objects by owner under its
// own name and key. WithOwnerIndex makes ByOwnerIndex query that index
// instead of the one conv derives.
func ExampleResource_WithOwnerIndex() {
	byInstance := informers.Index[*corev1.ConfigMap]{
		Name: "by-instance",
		Fn: func(cm *corev1.ConfigMap) []string {
			return []string{cm.Namespace + "/" + cm.Labels["app.kubernetes.io/instance"]}
		},
	}
	cluster := fakeClient(
		&corev1.ConfigMap{Namespace: "default", Name: "web-settings", Labels: map[string]string{"app.kubernetes.io/instance": "web"}},
		&corev1.ConfigMap{Namespace: "default", Name: "api-settings", Labels: map[string]string{"app.kubernetes.io/instance": "api"}},
	)
	cache := informers.NewSet().Watch[*corev1.ConfigMap](informers.NewCluster(cluster), configMapsGVR, informers.WithIndex(byInstance))
	defer cache.Close()
	if !cache.WaitForSync(context.Background()) {
		return
	}

	configMaps := resource.New(conv, cache, cluster, configMapsGVR, newConfigMap).WithOwnerIndex(byInstance)
	owned, _ := configMaps.ByOwnerIndex("default/web")
	fmt.Println(names(owned))

	// Output:
	// [default/web-settings]
}

// Each web Widget also keeps a copy of its settings in the shared "edge"
// namespace. The owner index keys that copy by its own namespace, so no one
// key finds both. WithOwnerLookup answers ByOwnerIndex by querying the index
// under both.
func ExampleResource_WithOwnerLookup() {
	edgeCopy := ownedBy("web", "web-settings")
	edgeCopy.Namespace = "edge"
	configMaps := watchConfigMaps(ownedBy("web", "web-settings"), edgeCopy)
	defer configMaps.Cache().Close()

	inBoth := configMaps.WithOwnerLookup(func(owner string) ([]*corev1.ConfigMap, error) {
		_, name, _ := strings.Cut(owner, "/")
		home, err := configMaps.Cache().ByIndex(configMaps.OwnerIndex(), owner)
		if err != nil {
			return nil, err
		}
		edge, err := configMaps.Cache().ByIndex(configMaps.OwnerIndex(), "edge/"+name)
		return append(home, edge...), err
	})

	one, _ := configMaps.ByOwnerIndex("default/web")
	both, _ := inBoth.ByOwnerIndex("default/web")
	fmt.Println("owner index:", names(one))
	fmt.Println("owner lookup:", names(both))

	// Output:
	// owner index: [default/web-settings]
	// owner lookup: [default/web-settings edge/web-settings]
}

// A Widget in "default" owns a ConfigMap in "web-system", where an owner
// reference cannot point. OwnerLabels writes the owner's namespace into a
// label, and OwnerKeys reads it back, so the owner index finds the Widget
// across namespaces.
func ExampleConventions_OwnerKeys() {
	crossNamespace := conv
	crossNamespace.OwnerNamespaceLabel = "example.authzed.com/owner-namespace"

	web := ownerOf(widget.New("web"))
	cm := &corev1.ConfigMap{
		Namespace:   "web-system",
		Name:        "web-settings",
		Labels:      crossNamespace.OwnerLabels(web),
		Annotations: map[string]string{crossNamespace.OwnerAnnotationKey(web): owned},
	}

	fmt.Println("labels:", cm.Labels)
	fmt.Println("same namespace:", conv.OwnerKeys(cm))
	fmt.Println("cross namespace:", crossNamespace.OwnerKeys(cm))
	fmt.Println("owner field manager:", crossNamespace.OwnerFieldManager(web))

	// Output:
	// labels: map[example.authzed.com/managed:true example.authzed.com/owner-namespace:default]
	// same namespace: [web-system/web]
	// cross namespace: [default/web]
	// owner field manager: widget-controller-owner-default-web
}

// ownerOf is the key of a Widget in the default namespace.
func ownerOf(w *widget.Widget) types.NamespacedName {
	return types.NamespacedName{Namespace: "default", Name: w.Name}
}

// newConfigMap is the patch constructor a Resource needs: an empty apply
// configuration for nn.
func newConfigMap(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
	return applycorev1.ConfigMap(nn.Name, nn.Namespace)
}

// ownedBy is a managed ConfigMap in default, annotated as owned by the
// Widget named owner.
func ownedBy(owner, name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		Namespace:   "default",
		Name:        name,
		Labels:      conv.ManagedLabels(),
		Annotations: map[string]string{conv.OwnerAnnotationKey(ownerOf(widget.New(owner))): owned},
	}
}

// watchConfigMaps is a Resource over a synced cache of objs, with conv's
// owner index installed. The caller closes its Cache.
func watchConfigMaps(objs ...runtime.Object) *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration] {
	cluster := fakeClient(objs...)
	ownerIndex := resource.New[*corev1.ConfigMap](conv, nil, cluster, configMapsGVR, newConfigMap).OwnerIndex()
	cache := informers.NewSet().Watch[*corev1.ConfigMap](informers.NewCluster(cluster), configMapsGVR, informers.WithIndex(ownerIndex))
	cache.WaitForSync(context.Background())
	return resource.New(conv, cache, cluster, configMapsGVR, newConfigMap)
}

// run runs pass for the ConfigMap named nn with a queue that prints what it
// is told, the way a controller runs a pass for each key it pulls.
func run(nn types.NamespacedName, pass state.NewStep) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	q := queue.NewOperations(
		func() { fmt.Println("queue: done") },
		func(time.Duration) { fmt.Println("queue: requeue") },
		cancel,
	)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, q)
	state.Run(settingsName.Set(ctx, nn), pass)
}

// fakeClient is a fake dynamic client that serves objs and applies writes
// as an API server does.
func fakeClient(objs ...runtime.Object) dynamic.Interface {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return fake.NewClient(scheme, fake.WithObjects(objs...), fake.WithAPIServerSemantics())
}

// names returns the sorted namespace/name of each object.
func names[K metav1.Object](objs []K) []string {
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		out = append(out, o.GetNamespace()+"/"+o.GetName())
	}
	slices.Sort(out)
	return out
}
