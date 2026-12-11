//go:build dsk

package dsk_test

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/client/fake"
	dsk "github.com/authzed/controller-idioms/dsk"
)

// seenEvent is one event a selector watch delivered.
type seenEvent struct {
	typ    watch.EventType
	name   string
	labels map[string]string
	rv     string
}

// selectorWatch records the events of one configmap watch on app=x.
type selectorWatch struct {
	mu     sync.Mutex
	events []seenEvent
}

func openSelectorWatch(t *testing.T, client dynamic.Interface) *selectorWatch {
	t.Helper()
	w, err := client.Resource(writePathCmGVR).Namespace("default").Watch(t.Context(), metav1.ListOptions{LabelSelector: "app=x", ResourceVersion: listRV(t, client, "app=x")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	sw := &selectorWatch{}
	go func() {
		for ev := range w.ResultChan() {
			u, ok := ev.Object.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			sw.mu.Lock()
			sw.events = append(sw.events, seenEvent{typ: ev.Type, name: u.GetName(), labels: u.GetLabels(), rv: u.GetResourceVersion()})
			sw.mu.Unlock()
		}
	}()
	return sw
}

// seen returns the events delivered so far, once every delivery has settled.
func (sw *selectorWatch) seen() []seenEvent {
	synctest.Wait()
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return append([]seenEvent(nil), sw.events...)
}

// tickNow runs Tick and fails if it waited for anything.
func tickNow(t *testing.T, d *dsk.DSK) {
	t.Helper()
	start := time.Now()
	d.Tick()
	if waited := time.Since(start); waited != 0 {
		t.Fatalf("Tick waited %v", waited)
	}
}

func labelledConfigMap(name string, labels map[string]string) *unstructured.Unstructured {
	cm := testConfigMap(name)
	cm.SetLabels(labels)
	return cm
}

func TestWatch_RelabelIntoSelectorAdds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		sw := openSelectorWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")

		created, err := cms.Create(t.Context(), testConfigMap("cm1"), metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		if got := sw.seen(); len(got) != 0 {
			t.Fatalf("after creating an unlabelled object: want no events, got %v", got)
		}

		created.SetLabels(map[string]string{"app": "x"})
		if _, err := cms.Update(t.Context(), created, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		got := sw.seen()
		if len(got) != 1 || got[0].typ != watch.Added || got[0].name != "cm1" {
			t.Fatalf("after labelling into the selector: want one ADDED cm1, got %v", got)
		}
	})
}

func TestWatch_RelabelOutOfSelectorDeletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		seed := labelledConfigMap("cm1", map[string]string{"app": "x"})
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics(), fake.WithObjects(seed)))
		sw := openSelectorWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")

		stored, err := cms.Get(t.Context(), "cm1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stored.SetLabels(nil)
		updated, err := cms.Update(t.Context(), stored, metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		got := sw.seen()
		if len(got) != 1 || got[0].typ != watch.Deleted || got[0].name != "cm1" {
			t.Fatalf("after labelling out of the selector: want one DELETED cm1, got %v", got)
		}
		if got[0].labels["app"] != "x" {
			t.Fatalf("DELETED carries labels %v, want the object the watch last saw (app=x)", got[0].labels)
		}
		if got[0].rv != updated.GetResourceVersion() {
			t.Fatalf("DELETED carries resourceVersion %q, want the relabel's %q", got[0].rv, updated.GetResourceVersion())
		}

		// The object has left the watch: further writes to it are not seen.
		if err := cms.Delete(t.Context(), "cm1", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		if got := sw.seen(); len(got) != 1 {
			t.Fatalf("after deleting an object that left the selector: want no new events, got %v", got)
		}
	})
}

func TestWatch_RelabelOutAfterAddDeletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		sw := openSelectorWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")

		created, err := cms.Create(t.Context(), labelledConfigMap("cm1", map[string]string{"app": "x"}), metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		created.SetLabels(map[string]string{"app": "y"})
		if _, err := cms.Update(t.Context(), created, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		got := sw.seen()
		if len(got) != 2 || got[0].typ != watch.Added || got[1].typ != watch.Deleted {
			t.Fatalf("want ADDED then DELETED, got %v", got)
		}
	})
}

func TestWatch_DeleteOfNonMatchingObjectNotExpected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		sw := openSelectorWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")

		if _, err := cms.Create(t.Context(), testConfigMap("cm1"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := cms.Delete(t.Context(), "cm1", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		if got := sw.seen(); len(got) != 0 {
			t.Fatalf("want no events for an object outside the selector, got %v", got)
		}
	})
}

// A selector watch on a resource client-go's scheme does not know takes its
// initial objects with the kind an earlier list carried, as an informer's
// reflector lists before it watches.
func TestWatch_UnknownKindSeedsFromEarlierList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
		widget := &unstructured.Unstructured{}
		widget.SetAPIVersion("example.com/v1")
		widget.SetKind("Widget")
		widget.SetNamespace("default")
		widget.SetName("w1")
		widget.SetLabels(map[string]string{"app": "x"})
		client := d.Dynamic(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{gvr: "WidgetList"}, widget))
		widgets := client.Resource(gvr).Namespace("default")

		listed, err := widgets.List(t.Context(), metav1.ListOptions{LabelSelector: "app=x"})
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Items) != 1 {
			t.Fatalf("List: want 1 widget, got %d", len(listed.Items))
		}
		w, err := widgets.Watch(t.Context(), metav1.ListOptions{LabelSelector: "app=x", ResourceVersion: listed.GetResourceVersion()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
		var mu sync.Mutex
		var got []watch.EventType
		go func() {
			for ev := range w.ResultChan() {
				mu.Lock()
				got = append(got, ev.Type)
				mu.Unlock()
			}
		}()

		stored := listed.Items[0].DeepCopy()
		stored.SetLabels(nil)
		if _, err := widgets.Update(t.Context(), stored, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 || got[0] != watch.Deleted {
			t.Fatalf("want one DELETED, got %v", got)
		}
	})
}

// With no kind to list initial objects with, a matching object's DELETED still
// reaches the watch, so the event the delete counted arrives.
func TestWatch_UnknownKindDeleteOfMatchingObject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
		widget := &unstructured.Unstructured{}
		widget.SetAPIVersion("example.com/v1")
		widget.SetKind("Widget")
		widget.SetNamespace("default")
		widget.SetName("w1")
		widget.SetLabels(map[string]string{"app": "x"})
		client := d.Dynamic(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{gvr: "WidgetList"}, widget))
		widgets := client.Resource(gvr).Namespace("default")

		// No List, so DSK has no kind to seed the watch with. With no
		// resourceVersion to start from, the watch first gets an ADDED of w1,
		// as from an apiserver.
		w, err := widgets.Watch(t.Context(), metav1.ListOptions{LabelSelector: "app=x"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
		var mu sync.Mutex
		var got []watch.EventType
		go func() {
			for ev := range w.ResultChan() {
				mu.Lock()
				got = append(got, ev.Type)
				mu.Unlock()
			}
		}()

		if err := widgets.Delete(t.Context(), "w1", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if len(got) == 0 || got[len(got)-1] != watch.Deleted || slices.Index(got, watch.Deleted) != len(got)-1 {
			t.Fatalf("want one DELETED, delivered last, got %v", got)
		}
	})
}

// With no kind to list initial objects with, relabelling a pre-existing
// matching object out sends the watch nothing, and Tick does not wait for it.
func TestWatch_UnknownKindRelabelOutDoesNotHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
		widget := &unstructured.Unstructured{}
		widget.SetAPIVersion("example.com/v1")
		widget.SetKind("Widget")
		widget.SetNamespace("default")
		widget.SetName("w1")
		widget.SetLabels(map[string]string{"app": "x"})
		client := d.Dynamic(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{gvr: "WidgetList"}, widget))
		widgets := client.Resource(gvr).Namespace("default")

		w, err := widgets.Watch(t.Context(), metav1.ListOptions{LabelSelector: "app=x"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
		go func() {
			for range w.ResultChan() {
			}
		}()

		stored, err := widgets.Get(t.Context(), "w1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stored.SetLabels(nil)
		if _, err := widgets.Update(t.Context(), stored, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		synctest.Wait()
	})
}

// handlerCalls counts one informer handler's calls by kind.
type handlerCalls struct {
	adds, updates, deletes atomic.Int32
}

func (c *handlerCalls) handler() cache.ResourceEventHandler {
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { c.adds.Add(1) },
		UpdateFunc: func(any, any) { c.updates.Add(1) },
		DeleteFunc: func(any) { c.deletes.Add(1) },
	}
}

func (c *handlerCalls) check(t *testing.T, name string, adds, updates, deletes int32) {
	t.Helper()
	if a, u, d := c.adds.Load(), c.updates.Load(), c.deletes.Load(); a != adds || u != updates || d != deletes {
		t.Fatalf("%s handler: got %d adds, %d updates, %d deletes; want %d, %d, %d", name, a, u, d, adds, updates, deletes)
	}
}

// Two informers on one GVR, one on app=x and one on everything: each event is
// credited to the handlers of the informer whose watch delivers it, so Tick
// waits for exactly the calls that happen.
func TestWatch_TwoInformersOneGVR(t *testing.T) {
	// The fake object tracker does not support the watchList protocol.
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")

	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		selected := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, "default",
			func(o *metav1.ListOptions) { o.LabelSelector = "app=x" })
		all := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, "default", nil)
		appX := labels.SelectorFromSet(labels.Set{"app": "x"})

		var selectedCalls, allCalls handlerCalls
		selectedInf := d.WrapInformer(client, writePathCmGVR, "default", appX, selected.ForResource(writePathCmGVR).Informer())
		if _, err := selectedInf.AddEventHandler(selectedCalls.handler()); err != nil {
			t.Fatal(err)
		}
		allInf := d.WrapInformer(client, writePathCmGVR, "default", nil, all.ForResource(writePathCmGVR).Informer())
		if _, err := allInf.AddEventHandler(allCalls.handler()); err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		selected.Start(ctx.Done())
		all.Start(ctx.Done())
		selected.WaitForCacheSync(ctx.Done())
		all.WaitForCacheSync(ctx.Done())
		synctest.Wait()

		cms := client.Resource(writePathCmGVR).Namespace("default")
		labelled, err := cms.Create(ctx, labelledConfigMap("cm1", map[string]string{"app": "x"}), metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cms.Create(ctx, testConfigMap("cm2"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if buf := d.Buffer(); len(buf) != 3 {
			t.Fatalf("Buffer: want 3 events (cm1 to both watches, cm2 to one), got %d", len(buf))
		}
		tickNow(t, d)
		selectedCalls.check(t, "app=x", 1, 0, 0)
		allCalls.check(t, "everything", 2, 0, 0)

		// Relabelling cm1 out deletes it from the app=x informer.
		labelled.SetLabels(nil)
		if _, err := cms.Update(ctx, labelled, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		tickNow(t, d)
		selectedCalls.check(t, "app=x", 1, 0, 1)
		allCalls.check(t, "everything", 2, 1, 0)
		synctest.Wait()
	})
}

// A watch with no selector still sees every write.
func TestWatch_NoSelectorSeesEverything(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		openWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")
		created, err := cms.Create(t.Context(), testConfigMap("cm1"), metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		created.SetLabels(map[string]string{"app": "x"})
		if _, err := cms.Update(t.Context(), created, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := cms.Delete(t.Context(), "cm1", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if buf := d.Buffer(); len(buf) != 3 {
			t.Fatalf("Buffer: want 3 events, got %d", len(buf))
		}
		tickNow(t, d)
		// Let the deliveries finish before the watch is stopped.
		synctest.Wait()
	})
}
