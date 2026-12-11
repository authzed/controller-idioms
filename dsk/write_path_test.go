//go:build dsk

package dsk_test

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	"github.com/authzed/controller-idioms/client/fake"
	dsk "github.com/authzed/controller-idioms/dsk"
)

var writePathCmGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

func applyConfigMap(t *testing.T, client dynamic.Interface, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	t.Helper()
	return client.Resource(writePathCmGVR).Namespace("default").Apply(t.Context(), obj.GetName(), obj, metav1.ApplyOptions{FieldManager: "test"})
}

// openWatch opens a configmap watch, so writes are expected, and drains it.
// listRV lists ConfigMaps in "default" and returns the list's resourceVersion,
// for a watch that starts after the objects the caller already knows, as an
// informer's does. A watch with no resourceVersion first gets an ADDED for
// every existing object.
func listRV(t *testing.T, client dynamic.Interface, selector string) string {
	t.Helper()
	list, err := client.Resource(writePathCmGVR).Namespace("default").List(t.Context(), metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		t.Fatal(err)
	}
	return list.GetResourceVersion()
}

func openWatch(t *testing.T, client dynamic.Interface) watch.Interface {
	t.Helper()
	w, err := client.Resource(writePathCmGVR).Namespace("default").Watch(t.Context(), metav1.ListOptions{ResourceVersion: listRV(t, client, "")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	go func() {
		for range w.ResultChan() {
		}
	}()
	return w
}

func TestDynamic_ApplyKeepsManagedFields(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme))
		cm := testConfigMap("cm1")
		cm.Object["data"] = map[string]any{"k": "v"}
		got, err := applyConfigMap(t, client, cm)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.GetManagedFields()) == 0 {
			t.Fatalf("apply result has no managedFields: %v", got.Object)
		}
	})
}

func TestDynamic_ApplyExpectsOneEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme))
		openWatch(t, client)
		if _, err := applyConfigMap(t, client, testConfigMap("cm1")); err != nil {
			t.Fatal(err)
		}
		if got := d.Buffer(); len(got) != 1 {
			t.Fatalf("Buffer: want 1 event, got %d", len(got))
		}
		d.Tick()
	})
}

func TestDynamic_RejectedApplyReturnsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme))
		openWatch(t, client)
		cm := testConfigMap("cm1")
		cm.SetUID(types.UID("does-not-exist"))
		_, err := applyConfigMap(t, client, cm)
		if !apierrors.IsConflict(err) {
			t.Fatalf("want Conflict, got %v", err)
		}
		if _, err := client.Resource(writePathCmGVR).Namespace("default").Get(t.Context(), "cm1", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("rejected apply created an object: Get err = %v", err)
		}
		d.Tick()
	})
}

// A strategic merge patch through a DSK-wrapped dynamic client reaches the
// fake and is applied.
func TestDynamic_StrategicMergePatch(t *testing.T) {
	client := dsk.New(t).Dynamic(fake.NewClient(clientgoscheme.Scheme))
	rss := client.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("ns")
	dep := &unstructured.Unstructured{}
	dep.SetAPIVersion("apps/v1")
	dep.SetKind("Deployment")
	dep.SetName("dep")
	ctx := t.Context()
	if _, err := rss.Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	patch := []byte(`{"metadata":{"labels":{"adopted":"yes"}}}`)
	got, err := rss.Patch(ctx, "dep", types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		t.Fatalf("strategic merge patch: %v", err)
	}
	if got.GetLabels()["adopted"] != "yes" {
		t.Fatalf("patch not applied: %v", got.GetLabels())
	}
}

func TestDynamic_NoOpWriteDoesNotHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		openWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")
		cm := testConfigMap("cm1")
		cm.Object["data"] = map[string]any{"k": "v"}
		created, err := cms.Create(t.Context(), cm, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		d.Tick()

		got, err := cms.Update(t.Context(), created, metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.GetResourceVersion() != created.GetResourceVersion() {
			t.Fatalf("identical update changed resourceVersion %s -> %s", created.GetResourceVersion(), got.GetResourceVersion())
		}
		if buf := d.Buffer(); len(buf) != 0 {
			t.Fatalf("Buffer after no-op update: want 0 events, got %d", len(buf))
		}
		d.Tick()
	})
}

// Without apiserver semantics the tracker keeps the resourceVersion a write
// carries and still sends an event, so a write that keeps it is not a no-op.
func TestDynamic_PlainFakeSameRVWriteIsExpected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		seed := testConfigMap("cm1")
		seed.SetResourceVersion("1")
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithObjects(seed)))
		openWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")
		got, err := cms.Get(t.Context(), "cm1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got.Object["data"] = map[string]any{"k": "v"}
		updated, err := cms.Update(t.Context(), got, metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rv := updated.GetResourceVersion(); rv != "1" {
			t.Fatalf("plain tracker changed resourceVersion to %q", rv)
		}
		if buf := d.Buffer(); len(buf) != 1 {
			t.Fatalf("Buffer: want the update's event, got %d events", len(buf))
		}
		d.Tick()
	})
}

// d.Typed on a k8sfake.Clientset runs the reactors the clientset already had.
func TestTyped_WritesUseClientsetChain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		underlying := k8sfake.NewSimpleClientset()
		rejected := errors.New("rejected by the clientset's reactor")
		underlying.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, rejected
		})
		client := d.Typed(underlying)
		ctx := t.Context()
		w, err := client.CoreV1().ConfigMaps("default").Watch(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
		go func() {
			for range w.ResultChan() {
			}
		}()
		sw, err := client.CoreV1().Secrets("default").Watch(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sw.Stop)

		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm1", Namespace: "default"}}
		if _, err := client.CoreV1().ConfigMaps("default").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if buf := d.Buffer(); len(buf) != 1 {
			t.Fatalf("Buffer: want 1 event, got %d", len(buf))
		}
		d.Tick()

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: "default"}}
		if _, err := client.CoreV1().Secrets("default").Create(ctx, secret, metav1.CreateOptions{}); !errors.Is(err, rejected) {
			t.Fatalf("want the clientset reactor's error, got %v", err)
		}
		d.Tick()
	})
}

type bufferedEvent struct {
	typ  watch.EventType
	kind string
	name string
}

func bufferedEvents(buf []dsk.PendingEvent) []bufferedEvent {
	out := make([]bufferedEvent, len(buf))
	for i, pe := range buf {
		u := pe.Object.(*unstructured.Unstructured)
		out[i] = bufferedEvent{typ: pe.Type, kind: u.GetKind(), name: u.GetName()}
	}
	return out
}

// A delete event carries the deleted object's last resourceVersion, which is
// older than the create of b; an apiserver still sends it last on the watch.
// A delete of an object with finalizers, on a client with API server
// semantics, keeps the object and sends MODIFIED: the buffer waits for it.
// Removing the last finalizer then sends MODIFIED and DELETED.
func TestBuffer_DeleteOfFinalizedObject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		openWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")
		cm := testConfigMap("a")
		cm.SetFinalizers([]string{"example.com/f"})
		if _, err := cms.Create(t.Context(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		d.Tick()

		if err := cms.Delete(t.Context(), "a", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if got, want := bufferedEvents(d.Buffer()), []bufferedEvent{{watch.Modified, "ConfigMap", "a"}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("after delete: got %v, want %v", got, want)
		}
		d.Tick()
		if !d.IsSteady() {
			t.Fatal("not steady after the marking event was delivered")
		}

		// Deleting again changes nothing and owes nothing.
		if err := cms.Delete(t.Context(), "a", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := d.Buffer(); len(got) != 0 {
			t.Fatalf("a second delete sent %v", bufferedEvents(got))
		}

		marked, err := cms.Get(t.Context(), "a", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		marked.SetFinalizers(nil)
		if _, err := cms.Update(t.Context(), marked, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		got := bufferedEvents(d.Buffer())
		want := []bufferedEvent{{watch.Modified, "ConfigMap", "a"}, {watch.Deleted, "ConfigMap", "a"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("after the last finalizer: got %v, want %v", got, want)
		}
	})
}

// A patch that removes the last finalizer of an object marked for deletion
// owes both events too: the MODIFIED and the DELETED share its
// resourceVersion, and Buffer waits for both.
func TestBuffer_PatchRemovingLastFinalizerOwesDeleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		openWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")
		cm := testConfigMap("a")
		cm.SetFinalizers([]string{"example.com/f"})
		if _, err := cms.Create(t.Context(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := cms.Delete(t.Context(), "a", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		d.Tick()

		patch := []byte(`{"metadata":{"finalizers":null}}`)
		if _, err := cms.Patch(t.Context(), "a", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
		got := bufferedEvents(d.Buffer())
		want := []bufferedEvent{{watch.Modified, "ConfigMap", "a"}, {watch.Deleted, "ConfigMap", "a"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("after the patch: got %v, want %v", got, want)
		}
		d.Tick()
		if !d.IsSteady() {
			t.Fatal("not steady after both events were delivered")
		}
	})
}

// TickUntilSteady must not return while an event a reconcile's write owes
// has yet to arrive: steady means nothing left to deliver.
func TestTickUntilSteady_WaitsForEventsOwedByReconciles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		openWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")
		if _, err := cms.Create(t.Context(), testConfigMap("a"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		d.Tick()

		q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{})
		t.Cleanup(q.ShutDown)
		go func() {
			for n := 0; ; n++ {
				key, shutdown := q.Get()
				if shutdown {
					return
				}
				cm, err := cms.Get(t.Context(), key, metav1.GetOptions{})
				if err == nil {
					cm.Object["data"] = map[string]any{"n": strconv.Itoa(n)}
					_, _ = cms.Update(t.Context(), cm, metav1.UpdateOptions{})
				}
				q.Done(key)
			}
		}()
		synctest.Wait() // the worker waits in Get, as a started controller's does
		q.Add("a")
		d.TickUntilSteady(5)
		if got := d.Buffer(); len(got) != 0 {
			t.Fatalf("steady with %d event(s) still to deliver: %v", len(got), bufferedEvents(got))
		}
	})
}

func TestBuffer_DeleteKeepsWatchOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		openWatch(t, client)
		cms := client.Resource(writePathCmGVR).Namespace("default")
		for _, name := range []string{"a", "b"} {
			if _, err := cms.Create(t.Context(), testConfigMap(name), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := cms.Delete(t.Context(), "a", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		got := bufferedEvents(d.Buffer())
		want := []bufferedEvent{
			{watch.Added, "ConfigMap", "a"},
			{watch.Added, "ConfigMap", "b"},
			{watch.Deleted, "ConfigMap", "a"},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Buffer order:\n got %v\nwant %v", got, want)
		}
		d.Tick()
	})
}

// Across watches, events still follow resourceVersion; a delete sorts by the
// resourceVersion of the event before it on its own watch.
func TestBuffer_CrossWatchOrderFollowsRV(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		openWatch(t, client)
		secretsGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
		sw, err := client.Resource(secretsGVR).Namespace("default").Watch(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sw.Stop)
		go func() {
			for range sw.ResultChan() {
			}
		}()
		cms := client.Resource(writePathCmGVR).Namespace("default")
		secrets := client.Resource(secretsGVR).Namespace("default")
		secret := func(name string) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata":   map[string]any{"name": name, "namespace": "default"},
			}}
		}
		ctx := t.Context()
		// RVs: cm a 1, secret s1 2, cm b 3, delete cm a (carries 1), secret s2 4.
		if _, err := cms.Create(ctx, testConfigMap("a"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := secrets.Create(ctx, secret("s1"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := cms.Create(ctx, testConfigMap("b"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := cms.Delete(ctx, "a", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := secrets.Create(ctx, secret("s2"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		got := bufferedEvents(d.Buffer())
		want := []bufferedEvent{
			{watch.Added, "ConfigMap", "a"},
			{watch.Added, "Secret", "s1"},
			{watch.Added, "ConfigMap", "b"},
			{watch.Deleted, "ConfigMap", "a"},
			{watch.Added, "Secret", "s2"},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Buffer order:\n got %v\nwant %v", got, want)
		}
		d.Tick()
	})
}

func TestDynamic_FaultedWriteDoesNotHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme))
		openWatch(t, client)
		boom := errors.New("boom")
		d.InjectFault(dsk.ErrorFault(boom).OnVerb("create"))
		_, err := client.Resource(writePathCmGVR).Namespace("default").Create(t.Context(), testConfigMap("cm1"), metav1.CreateOptions{})
		if !errors.Is(err, boom) {
			t.Fatalf("want fault error, got %v", err)
		}
		d.Tick()
	})
}
