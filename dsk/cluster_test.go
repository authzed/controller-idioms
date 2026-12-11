//go:build dsk

package dsk_test

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/dynamic"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/client/fake"
	dsk "github.com/authzed/controller-idioms/dsk"
	"github.com/authzed/controller-idioms/informers"
)

// newTwoClusters returns a DSK over clusters "a" and "b", each a fake client,
// an informers.Set wired for DSK, the two wrapped clients, and b's
// underlying fake.
func newTwoClusters(t *testing.T) (*dsk.DSK, *informers.Set, dynamic.Interface, dynamic.Interface, dynamic.Interface) {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	d := dsk.New(t)
	rawB := fake.NewClient(s)
	a := d.Dynamic(fake.NewClient(s), dsk.InCluster("a"))
	b := d.Dynamic(rawB, dsk.InCluster("b"))
	set := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer))
	return d, set, a, b, rawB
}

func createCM(t *testing.T, c dynamic.Interface, name string) error {
	t.Helper()
	_, err := c.Resource(cmGVR).Namespace("default").Create(t.Context(), testConfigMap(name), metav1.CreateOptions{})
	return err
}

func TestFaultOnClusterOnlyHitsThatCluster(t *testing.T) {
	d, _, a, b, _ := newTwoClusters(t)
	d.InjectFault(dsk.ErrorFault(errors.New("boom")).OnCluster("a"))

	if err := createCM(t, a, "x"); err == nil || err.Error() != "boom" {
		t.Fatalf("write to a: got %v, want boom", err)
	}
	if err := createCM(t, b, "x"); err != nil {
		t.Fatalf("write to b: %v", err)
	}
}

func TestPartitionFailsRequests(t *testing.T) {
	d, _, a, b, _ := newTwoClusters(t)
	if err := createCM(t, b, "before"); err != nil {
		t.Fatal(err)
	}
	h := d.Partition("b")

	ri := b.Resource(cmGVR).Namespace("default")
	ctx := t.Context()
	_, getErr := ri.Get(ctx, "before", metav1.GetOptions{})
	_, listErr := ri.List(ctx, metav1.ListOptions{})
	createErr := createCM(t, b, "during")
	_, applyErr := ri.Apply(ctx, "before", testConfigMap("before"), metav1.ApplyOptions{FieldManager: "test"})
	for name, err := range map[string]error{"get": getErr, "list": listErr, "create": createErr, "apply": applyErr} {
		if !utilnet.IsConnectionRefused(err) {
			t.Errorf("%s on a partitioned cluster: got %v, want connection refused", name, err)
		}
	}
	if err := createCM(t, a, "unaffected"); err != nil {
		t.Fatalf("a must be unaffected: %v", err)
	}

	d.RemoveFault(h)
	if _, err := ri.Get(ctx, "before", metav1.GetOptions{}); err != nil {
		t.Fatalf("after healing: %v", err)
	}
}

func TestPartitionHoldsThenDeliversInOrder(t *testing.T) {
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")
	synctest.Test(t, func(t *testing.T) {
		d, set, _, b, rawB := newTwoClusters(t)
		cms := set.Watch[*corev1.ConfigMap](informers.NewCluster(b), cmGVR)
		defer cms.Close()
		var mu sync.Mutex
		var seen []string
		if _, err := cms.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: func(obj any) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, obj.(*corev1.ConfigMap).Name)
		}}); err != nil {
			t.Fatal(err)
		}
		if !cms.WaitForSync(t.Context()) {
			t.Fatal("cache did not sync")
		}

		h := d.Partition("b")
		// Another actor writes to b while it is cut off from the controller.
		tracker := rawB.(interface {
			Tracker() k8stesting.ObjectTracker
		}).Tracker()
		for _, name := range []string{"one", "two", "three"} {
			if err := tracker.Add(testConfigMap(name)); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		d.Tick()
		mu.Lock()
		if len(seen) != 0 {
			t.Fatalf("events delivered during the partition: %v", seen)
		}
		mu.Unlock()

		d.RemoveFault(h)
		d.Tick()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(seen, []string{"one", "two", "three"}) {
			t.Fatalf("after healing: got %v, want one, two, three in order", seen)
		}
	})
}

// Events a partition holds are not pending work: a test that waits for the
// rest of the world to settle while a region is unreachable must not wait
// for them.
func TestPartitionHeldEventsDoNotBlockSteadiness(t *testing.T) {
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")
	synctest.Test(t, func(t *testing.T) {
		d, set, _, b, rawB := newTwoClusters(t)
		cms := set.Watch[*corev1.ConfigMap](informers.NewCluster(b), cmGVR)
		defer cms.Close()
		if !cms.WaitForSync(t.Context()) {
			t.Fatal("cache did not sync")
		}

		h := d.Partition("b")
		tracker := rawB.(interface {
			Tracker() k8stesting.ObjectTracker
		}).Tracker()
		if err := tracker.Add(testConfigMap("held")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !d.IsSteady() {
			t.Fatal("IsSteady must leave out events a partition holds")
		}
		d.TickUntilSteady(3)
		d.Advance(time.Minute)

		d.RemoveFault(h)
		if d.IsSteady() {
			t.Fatal("after healing, the held event is pending again")
		}
		d.TickUntilSteady(3)
	})
}

func TestTickWaitsAcrossClusters(t *testing.T) {
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")
	synctest.Test(t, func(t *testing.T) {
		d, set, a, b, _ := newTwoClusters(t)
		var adds [2]atomic.Int32
		for i, c := range []dynamic.Interface{a, b} {
			// The same GVR, namespace and selector on both clusters.
			cms := set.Watch[*corev1.ConfigMap](informers.NewCluster(c), cmGVR)
			defer cms.Close()
			if _, err := cms.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: func(any) { adds[i].Add(1) }}); err != nil {
				t.Fatal(err)
			}
			if !cms.WaitForSync(t.Context()) {
				t.Fatal("cache did not sync")
			}
		}

		if err := createCM(t, a, "in-a"); err != nil {
			t.Fatal(err)
		}
		if err := createCM(t, b, "in-b"); err != nil {
			t.Fatal(err)
		}
		d.Tick()
		if adds[0].Load() != 1 || adds[1].Load() != 1 {
			t.Fatalf("handler calls a=%d b=%d, want 1 each", adds[0].Load(), adds[1].Load())
		}
	})
}

// WaitForEvents counts the events Buffer would return, so it leaves out the
// events a partition holds.
func TestPartitionHeldEventsDoNotCountForWaitForEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := runtime.NewScheme()
		if err := corev1.AddToScheme(s); err != nil {
			t.Fatal(err)
		}
		ftb := &fakeTB{ctx: t.Context()}
		d := dsk.New(ftb, dsk.WithWaitBudget(time.Second))
		raw := fake.NewClient(s)
		b := d.Dynamic(raw, dsk.InCluster("b"))
		w, err := b.Resource(cmGVR).Namespace("default").Watch(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Stop()

		h := d.Partition("b")
		tracker := raw.(interface {
			Tracker() k8stesting.ObjectTracker
		}).Tracker()
		if err := tracker.Add(testConfigMap("held")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		d.WaitForEvents(1)
		if !ftb.hasFatal() {
			t.Fatal("WaitForEvents(1) returned with only a held event buffered")
		}
		if got := len(d.Buffer()); got != 0 {
			t.Fatalf("Buffer returned %d events during the partition, want 0", got)
		}

		d.RemoveFault(h)
		ftb.messages = nil
		d.WaitForEvents(1)
		if ftb.hasFatal() {
			t.Fatalf("WaitForEvents(1) after healing: %s", ftb.lastMessage())
		}
	})
}
