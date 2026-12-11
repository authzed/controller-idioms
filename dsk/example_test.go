//go:build dsk

package dsk_test

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/dsk"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/internal/widget"
)

// A controller gives each Widget a ConfigMap. Creating a Widget settles
// within two ticks, and the test says so.
func TestExample_TickUntilSteady(t *testing.T) {
	d := dsk.New(t)
	client := newClient(t, d)
	startSettingsController(t, d, client)

	create(t, client, widget.GVR, newWidget("web", 3))

	// Tick 1 delivers web, and the controller creates web-settings. Tick 2
	// delivers web-settings, and the controller has nothing left to do.
	// TickUntilSteady fails the test if the controller is not steady within
	// two ticks, as one that kept rewriting web-settings would not be.
	d.TickUntilSteady(2)

	if got := replicas(t, client, "web"); got != "3" {
		t.Fatalf("web-settings has replicas %q, want 3", got)
	}
}

// Someone left a stale web-settings behind, and then web was created. The
// controller may see the two events in either order, so the test delivers
// them in both orders, one Flush each. Widget first, the controller's Create
// finds web-settings already there; only web-settings' own event, which the
// controller watches for, brings web back to fix it.
func TestExample_BufferAndFlush(t *testing.T) {
	for _, widgetFirst := range []bool{false, true} {
		t.Run("widgetFirst="+strconv.FormatBool(widgetFirst), func(t *testing.T) {
			d := dsk.New(t)
			client := newClient(t, d)
			startSettingsController(t, d, client)

			create(t, client, configMapsGVR, newSettings("web", "1"))
			create(t, client, widget.GVR, newWidget("web", 3))

			events := d.Buffer() // web-settings, then web: the order they were written
			if widgetFirst {
				slices.Reverse(events)
			}
			d.Flush(events[:1]) // waits for the reconcile this event causes
			d.Flush(events[1:])
			// Step delivers what the controller's own writes caused, one
			// event at a time, until none is left. The bound stops a
			// controller that never settles, and IsSteady then fails.
			for range 10 {
				if !d.Step() {
					break
				}
			}
			if !d.IsSteady() {
				t.Fatal("not steady with no event left to deliver")
			}

			if got := replicas(t, client, "web"); got != "3" {
				t.Fatalf("web-settings has replicas %q, want 3", got)
			}
		})
	}
}

// d.WrapInformer, given to an informers.Set, lets Tick wait for the event
// handlers of every cache the Set builds. When Tick returns, the handlers
// have run, and every key they queued is in the queue.
func TestExample_WrapInformer(t *testing.T) {
	d := dsk.New(t)
	client := newClient(t, d)
	set := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer))
	widgets := set.Watch[*widget.Widget](informers.NewCluster(client), widget.GVR)
	defer widgets.Close()
	q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{})
	defer q.ShutDown()
	if _, err := widgets.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { q.Add(obj.(*widget.Widget).Name) },
	}); err != nil {
		t.Fatal(err)
	}
	if !widgets.WaitForSync(t.Context()) {
		t.Fatal("widgets did not sync")
	}

	create(t, client, widget.GVR, newWidget("web", 1))
	create(t, client, widget.GVR, newWidget("api", 1))
	d.Tick()

	// No sleep and no polling: both keys are queued. Nothing drains this
	// queue, so Tick did not wait for reconciles, and the test takes them.
	first, _ := q.Get()
	second, _ := q.Get()
	if got := []string{first, second}; !slices.Equal(got, []string{"web", "api"}) {
		t.Fatalf("queued %v, want [web api]", got)
	}
}

// A controller checks each Widget again five minutes after every pass, as a
// pass that ends in queue.RequeueAfter(5*time.Minute) does. Inside a
// testing/synctest bubble, Advance runs the next twelve minutes of that
// controller's life at once, and each pass runs exactly at its deadline.
func TestExample_Advance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := newClient(t, d)
		var passes []time.Time
		startController(t, d, client, func(string) (requeueAfter time.Duration) {
			passes = append(passes, time.Now())
			return 5 * time.Minute
		})

		create(t, client, widget.GVR, newWidget("web", 1))
		d.TickUntilSteady(1)

		// IsSteady cannot see a requeue that is not due yet. NextRequeue can.
		if next, ok := d.NextRequeue(); !ok || next != 5*time.Minute {
			t.Fatalf("NextRequeue() = %v, %v; want 5m0s, true", next, ok)
		}

		// Advance stops at each requeue's deadline and waits for its pass.
		// The twelve minutes are the bubble's, and take no real time.
		d.Advance(12 * time.Minute)

		// Each pass ran five minutes after the one before.
		sinceFirst := make([]time.Duration, 0, len(passes))
		for _, p := range passes {
			sinceFirst = append(sinceFirst, p.Sub(passes[0]))
		}
		want := []time.Duration{0, 5 * time.Minute, 10 * time.Minute}
		if !slices.Equal(sinceFirst, want) {
			t.Fatalf("web was reconciled at %v after its first pass, want %v", sinceFirst, want)
		}
		// Steady, with the pass at 15m still to come.
		if !d.IsSteady() || !d.HasPendingRequeues() {
			t.Fatal("want steady with a requeue pending")
		}
	})
}

// A controller records on each Widget's status the generation it has seen.
// The first status write fails with a conflict, as one that raced another
// writer would. The fault needs no change to the controller: it retries, and
// the test checks that it gets there.
func TestExample_InjectFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := newClient(t, d)
		var failures []error
		startController(t, d, client, func(name string) (requeueAfter time.Duration) {
			if err := markObserved(t, client, name); err != nil {
				failures = append(failures, err)
				return time.Second // try again in a second
			}
			return 0
		})

		conflict := apierrors.NewConflict(widget.GVR.GroupResource(), "web", errors.New("the object has been modified"))
		d.InjectFault(dsk.ErrorFault(conflict).OnVerb("update").OnSubresource("status").Times(1))

		create(t, client, widget.GVR, newWidget("web", 3))
		d.TickUntilSteady(2)
		if len(failures) != 1 || !apierrors.IsConflict(failures[0]) {
			t.Fatalf("failures = %v, want one conflict", failures)
		}

		// The retry is a requeue a second out. Advance fires it, and this
		// time the write goes through.
		d.Advance(time.Second)
		if got := observedGeneration(t, client, "web"); got != 1 {
			t.Fatalf("web has status.observedGeneration %d, want 1", got)
		}
		if !d.IsSteady() || d.HasPendingRequeues() {
			t.Fatal("want steady with nothing left to retry")
		}
	})
}

// Two regions, us and eu, each its own cluster. Three Widgets are written to
// eu, and then eu drops off the network before their watch events reach the
// controller. While it is cut off, requests to eu fail and its events stay
// in DSK. us carries on. When the partition heals, the next Tick delivers
// eu's events in the order they were written.
func TestExample_Partition(t *testing.T) {
	d := dsk.New(t)
	us := newClient(t, d, dsk.InCluster("us"))
	eu := newClient(t, d, dsk.InCluster("eu"))
	usQueue := queueNewWidgets(t, d, us)
	euQueue := queueNewWidgets(t, d, eu)

	for _, name := range []string{"a", "b", "c"} {
		create(t, eu, widget.GVR, newWidget(name, 1))
	}
	partition := d.Partition("eu")

	_, err := eu.Resource(widget.GVR).Namespace("default").Get(t.Context(), "a", metav1.GetOptions{})
	if !utilnet.IsConnectionRefused(err) {
		t.Fatalf("Get from eu: got %v, want connection refused", err)
	}
	create(t, us, widget.GVR, newWidget("web", 1))
	d.Tick()
	// us carries on; eu's events wait in DSK.
	if got, want := takeAll(usQueue), []string{"web"}; !slices.Equal(got, want) {
		t.Fatalf("queued %v from us, want %v", got, want)
	}
	if euQueue.Len() != 0 {
		t.Fatalf("queued %d Widgets from eu while it was cut off", euQueue.Len())
	}

	d.RemoveFault(partition)
	d.Tick()
	if got, want := takeAll(euQueue), []string{"a", "b", "c"}; !slices.Equal(got, want) {
		t.Fatalf("after healing, queued %v from eu, want %v", got, want)
	}
}

var configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

// startController runs a controller that calls reconcile for each Widget's
// name. A positive requeueAfter queues the name again after that long, as
// queue.RequeueAfter does.
func startController(t *testing.T, d *dsk.DSK, client dynamic.Interface, reconcile func(name string) (requeueAfter time.Duration)) {
	t.Helper()
	set := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer))
	widgets := set.Watch[*widget.Widget](informers.NewCluster(client), widget.GVR)
	q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{}, dsk.Drained())
	t.Cleanup(func() {
		q.ShutDown()
		widgets.Close()
	})
	if err := addHandler(widgets, cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { q.Add(obj.(*widget.Widget).Name) },
	}); err != nil {
		t.Fatal(err)
	}
	if !widgets.WaitForSync(t.Context()) {
		t.Fatal("widgets did not sync")
	}

	go func() {
		for {
			name, quit := q.Get()
			if quit {
				return
			}
			if after := reconcile(name); after > 0 {
				q.AddAfter(name, after)
			}
			q.Done(name)
		}
	}()
}

// newClient returns a fake cluster of Widgets and ConfigMaps, wrapped by d.
func newClient(t *testing.T, d *dsk.DSK, opts ...dsk.ClientOption) dynamic.Interface {
	t.Helper()
	// The fake's object tracker does not speak the watch-list protocol.
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := widget.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return d.Dynamic(fake.NewClient(scheme, fake.WithAPIServerSemantics()), opts...)
}

// queueNewWidgets returns a queue that a cache on client adds the name of
// each new Widget to. Nothing drains it: the test takes the names.
func queueNewWidgets(t *testing.T, d *dsk.DSK, client dynamic.Interface) workqueue.TypedRateLimitingInterface[string] {
	t.Helper()
	set := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer))
	widgets := set.Watch[*widget.Widget](informers.NewCluster(client), widget.GVR)
	q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{})
	t.Cleanup(func() {
		q.ShutDown()
		widgets.Close()
	})
	if err := addHandler(widgets, cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { q.Add(obj.(*widget.Widget).Name) },
	}); err != nil {
		t.Fatal(err)
	}
	if !widgets.WaitForSync(t.Context()) {
		t.Fatal("widgets did not sync")
	}
	return q
}

// takeAll takes every item in q, in queue order.
func takeAll(q workqueue.TypedRateLimitingInterface[string]) []string {
	var items []string
	for q.Len() > 0 {
		item, _ := q.Get()
		q.Done(item)
		items = append(items, item)
	}
	return items
}

// markObserved records on name's status the generation the controller has
// seen, with a live read and a status update.
func markObserved(t *testing.T, client dynamic.Interface, name string) error {
	widgets := client.Resource(widget.GVR).Namespace("default")
	u, err := widgets.Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if err := unstructured.SetNestedField(u.Object, u.GetGeneration(), "status", "observedGeneration"); err != nil {
		return err
	}
	_, err = widgets.UpdateStatus(t.Context(), u, metav1.UpdateOptions{})
	return err
}

func observedGeneration(t *testing.T, client dynamic.Interface, name string) int64 {
	t.Helper()
	u, err := client.Resource(widget.GVR).Namespace("default").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	return got
}

// startSettingsController runs a controller that gives each Widget a
// ConfigMap, <name>-settings, holding its replica count. It watches the
// ConfigMaps too, so a change to one sends its Widget back through the queue.
func startSettingsController(t *testing.T, d *dsk.DSK, client dynamic.Interface) {
	t.Helper()
	set := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer))
	cluster := informers.NewCluster(client)
	widgets := set.Watch[*widget.Widget](cluster, widget.GVR)
	settings := set.Watch[*corev1.ConfigMap](cluster, configMapsGVR)
	q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{}, dsk.Drained())
	t.Cleanup(func() {
		q.ShutDown()
		widgets.Close()
		settings.Close()
	})

	enqueue := func(key func(obj any) string) cache.ResourceEventHandler {
		return cache.ResourceEventHandlerFuncs{
			AddFunc:    func(obj any) { q.Add(key(obj)) },
			UpdateFunc: func(_, obj any) { q.Add(key(obj)) },
		}
	}
	for _, err := range []error{
		addHandler(widgets, enqueue(func(obj any) string { return obj.(*widget.Widget).Name })),
		addHandler(settings, enqueue(func(obj any) string { return obj.(*corev1.ConfigMap).Labels["widget"] })),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if !widgets.WaitForSync(t.Context()) || !settings.WaitForSync(t.Context()) {
		t.Fatal("caches did not sync")
	}

	go func() {
		for {
			name, quit := q.Get()
			if quit {
				return
			}
			syncSettings(t, client, widgets, settings, name)
			q.Done(name)
		}
	}()
}

func addHandler[K informers.Object](c *informers.Cache[K], h cache.ResourceEventHandler) error {
	_, err := c.AddEventHandler(h)
	return err
}

// syncSettings is the controller's reconcile. It reads both objects from its
// caches and drops write errors: a Create that finds web-settings already
// there fails, and web-settings' own event brings web back.
func syncSettings(t *testing.T, client dynamic.Interface, widgets *informers.Cache[*widget.Widget], settings *informers.Cache[*corev1.ConfigMap], name string) {
	w, ok := widgets.Get("default", name)
	if !ok {
		return
	}
	want := newSettings(name, strconv.Itoa(int(w.Spec.Replicas)))
	cms := client.Resource(configMapsGVR).Namespace("default")
	cm, ok := settings.Get("default", want.Name)
	switch {
	case !ok:
		_, _ = cms.Create(t.Context(), toUnstructured(t, want), metav1.CreateOptions{})
	case cm.Data["replicas"] != want.Data["replicas"]:
		want.ResourceVersion = cm.ResourceVersion
		_, _ = cms.Update(t.Context(), toUnstructured(t, want), metav1.UpdateOptions{})
	}
}

func newWidget(name string, replicas int32) *widget.Widget {
	w := widget.New(name)
	w.Namespace = "default"
	w.Spec.Replicas = replicas
	return w
}

func newSettings(widgetName, replicas string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      widgetName + "-settings",
			Labels:    map[string]string{"widget": widgetName},
		},
		Data: map[string]string{"replicas": replicas},
	}
}

// replicas reads the replica count from name's ConfigMap in the cluster.
func replicas(t *testing.T, client dynamic.Interface, name string) string {
	t.Helper()
	cm, err := client.Resource(configMapsGVR).Namespace("default").Get(t.Context(), name+"-settings", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, _, _ := unstructured.NestedString(cm.Object, "data", "replicas")
	return got
}

func create(t *testing.T, client dynamic.Interface, gvr schema.GroupVersionResource, obj runtime.Object) {
	t.Helper()
	if _, err := client.Resource(gvr).Namespace("default").Create(t.Context(), toUnstructured(t, obj), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func toUnstructured(t *testing.T, obj runtime.Object) *unstructured.Unstructured {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: u}
}
