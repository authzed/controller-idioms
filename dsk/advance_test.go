//go:build dsk

package dsk_test

import (
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/dynamicinformer"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/authzed/controller-idioms/client/fake"
	dsk "github.com/authzed/controller-idioms/dsk"
	"github.com/authzed/controller-idioms/informers"
)

// A controller that requeues with AddAfter(5m) is steady with a requeue
// pending; Advance(5m) fires the requeue and the controller reconciles again.
func TestAdvance_ReconcilesAfterRequeueDelay(t *testing.T) {
	// The fake object tracker does not support the watchList protocol.
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")

	synctest.Test(t, func(t *testing.T) {
		s := runtime.NewScheme()
		if err := corev1.AddToScheme(s); err != nil {
			t.Fatal(err)
		}

		// New, the queue and the controller all live inside the bubble.
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(s))
		factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, "default", nil)

		q := d.WrapTypedQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()))
		defer q.ShutDown()

		inf := d.WrapInformer(client, cmGVR, "default", nil, factory.ForResource(cmGVR).Informer())
		if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) { q.Add(obj.(*unstructured.Unstructured).GetName()) },
		}); err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		factory.Start(ctx.Done())
		factory.WaitForCacheSync(ctx.Done())
		// The reflector opens its watch after the initial list that
		// WaitForCacheSync waits for. Let it block on that watch before the
		// Create below, or the Added event can fall between list and watch.
		synctest.Wait()

		// The controller requeues each key once, five minutes out.
		var reconciles atomic.Int32
		go func() {
			for {
				key, quit := q.Get()
				if quit {
					return
				}
				if reconciles.Add(1) == 1 {
					q.AddAfter(key, 5*time.Minute)
				}
				q.Done(key)
			}
		}()

		if _, err := client.Resource(cmGVR).Namespace("default").Create(ctx, testConfigMap("cm1"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		d.TickUntilSteady(5)

		if got := reconciles.Load(); got != 1 {
			t.Fatalf("reconciles after first tick: got %d, want 1", got)
		}
		if !d.HasPendingRequeues() {
			t.Fatal("expected a pending requeue after AddAfter(5m)")
		}
		dur, ok := d.NextRequeue()
		if !ok || dur != 5*time.Minute {
			t.Fatalf("NextRequeue: got (%v, %v), want (5m, true)", dur, ok)
		}

		// One minute short of the deadline, nothing fires.
		d.Advance(4 * time.Minute)
		if got := reconciles.Load(); got != 1 {
			t.Fatalf("reconciles after 4m: got %d, want 1", got)
		}
		if dur, ok := d.NextRequeue(); !ok || dur != time.Minute {
			t.Fatalf("NextRequeue after 4m: got (%v, %v), want (1m, true)", dur, ok)
		}

		d.Advance(time.Minute)
		if got := reconciles.Load(); got != 2 {
			t.Fatalf("reconciles after 5m: got %d, want 2", got)
		}
		if !d.IsSteady() || d.HasPendingRequeues() {
			t.Fatalf("expected truly steady: IsSteady=%v HasPendingRequeues=%v", d.IsSteady(), d.HasPendingRequeues())
		}
	})
}

// IsSteady alone cannot see delayed requeues; HasPendingRequeues and
// NextRequeue can.
func TestAdvance_SteadyVersusPendingRequeue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		q := d.WrapTypedQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()))
		defer q.ShutDown()

		if !d.IsSteady() || d.HasPendingRequeues() {
			t.Fatal("expected truly steady before any requeue")
		}
		if _, ok := d.NextRequeue(); ok {
			t.Fatal("expected no next requeue before any requeue")
		}

		q.AddAfter("a", 2*time.Minute)
		q.AddAfter("a", time.Minute) // earlier deadline wins, as in the delaying queue
		q.AddAfter("b", 3*time.Minute)
		if !d.IsSteady() {
			t.Fatal("IsSteady should not see items in the delay heap")
		}
		if !d.HasPendingRequeues() {
			t.Fatal("expected pending requeues")
		}
		if dur, ok := d.NextRequeue(); !ok || dur != time.Minute {
			t.Fatalf("NextRequeue: got (%v, %v), want (1m, true)", dur, ok)
		}

		// A Get of "a" before its deadline comes from another Add and does not
		// resolve the delayed requeue.
		q.Add("a")
		item, _ := q.Get()
		q.Done(item)
		if dur, ok := d.NextRequeue(); !ok || dur != time.Minute {
			t.Fatalf("NextRequeue after early Get: got (%v, %v), want (1m, true)", dur, ok)
		}

		// No worker runs, so "a" surfaces in the queue and stays there.
		d.Advance(time.Minute)
		if d.IsSteady() {
			t.Fatal("expected not steady: requeued item is now in the queue")
		}
		item, _ = q.Get()
		if item != "a" {
			t.Fatalf("got %q, want a", item)
		}
		q.Done(item)
		if !d.IsSteady() || !d.HasPendingRequeues() {
			t.Fatalf("expected steady with b pending: IsSteady=%v HasPendingRequeues=%v", d.IsSteady(), d.HasPendingRequeues())
		}
		if dur, ok := d.NextRequeue(); !ok || dur != 2*time.Minute {
			t.Fatalf("NextRequeue for b: got (%v, %v), want (2m, true)", dur, ok)
		}

		d.Advance(2 * time.Minute)
		item, _ = q.Get()
		q.Done(item)
		if !d.IsSteady() || d.HasPendingRequeues() {
			t.Fatalf("expected truly steady: IsSteady=%v HasPendingRequeues=%v", d.IsSteady(), d.HasPendingRequeues())
		}
	})
}

// AddRateLimited requeues are pending but have no deadline DSK can see.
func TestAdvance_RateLimitedRequeueHasNoDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		q := d.WrapQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]()))
		defer q.ShutDown()

		q.AddRateLimited("a")
		if !d.HasPendingRequeues() {
			t.Fatal("expected a pending rate-limited requeue")
		}
		if _, ok := d.NextRequeue(); ok {
			t.Fatal("rate-limited requeues have no known deadline")
		}

		// The default controller rate limiter's first delay is 5ms.
		d.Advance(time.Second)
		item, _ := q.Get()
		q.Done(item)
		if !d.IsSteady() || d.HasPendingRequeues() {
			t.Fatalf("expected truly steady: IsSteady=%v HasPendingRequeues=%v", d.IsSteady(), d.HasPendingRequeues())
		}
	})
}

func TestAdvance_ShutDownClearsPendingRequeues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		q := d.WrapTypedQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()))
		q.AddAfter("a", time.Hour)
		q.ShutDown()
		if d.HasPendingRequeues() {
			t.Fatal("expected ShutDown to clear pending requeues")
		}
	})
}

// Advance stops at each requeue deadline and ticks, so each pass reads the
// value the previous pass wrote rather than a cache frozen at the start.
func TestAdvance_TicksAtEachRequeueDeadline(t *testing.T) {
	// The fake object tracker does not support the watchList protocol.
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		d := dsk.New(t)
		client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
		set := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer))
		cms := set.Watch[*corev1.ConfigMap](informers.NewCluster(client), cmGVR)
		defer cms.Close()

		q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{}, dsk.Drained())
		defer q.ShutDown()
		if _, err := cms.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) { q.Add(obj.(*corev1.ConfigMap).Name) },
		}); err != nil {
			t.Fatal(err)
		}
		if !cms.WaitForSync(ctx) {
			t.Fatal("cache did not sync")
		}

		var (
			mu    sync.Mutex
			reads []int
		)
		go func() {
			for {
				key, quit := q.Get()
				if quit {
					return
				}
				func() {
					defer q.Done(key)
					defer q.AddAfter(key, time.Minute)
					cm, ok := cms.Get("default", key)
					if !ok {
						return
					}
					n, _ := strconv.Atoi(cm.Data["value"])
					mu.Lock()
					reads = append(reads, n)
					mu.Unlock()
					u := counterConfigMap(n + 1)
					u.SetResourceVersion(cm.ResourceVersion)
					if _, err := client.Resource(cmGVR).Namespace("default").Update(ctx, u, metav1.UpdateOptions{}); err != nil {
						logLivef(t, "update: %v", err)
					}
				}()
			}
		}()

		if _, err := client.Resource(cmGVR).Namespace("default").Create(ctx, counterConfigMap(0), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		d.TickUntilSteady(5)
		d.Advance(5 * time.Minute)

		got, err := client.Resource(cmGVR).Namespace("default").Get(ctx, "counter", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if v, _, _ := unstructured.NestedString(got.Object, "data", "value"); v != "6" {
			t.Errorf("value = %q, want 6", v)
		}
		mu.Lock()
		defer mu.Unlock()
		if want := []int{0, 1, 2, 3, 4, 5}; !slices.Equal(reads, want) {
			t.Errorf("reads = %v, want %v", reads, want)
		}
	})
}

// Virtual time that passes while Advance settles counts against dur: a
// reconcile that sleeps does not make Advance overshoot.
func TestAdvance_EndsExactlyAfterDurWhenReconcilesSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{}, dsk.Drained())
		defer q.ShutDown()
		go func() {
			for {
				key, quit := q.Get()
				if quit {
					return
				}
				time.Sleep(30 * time.Second)
				q.AddAfter(key, time.Minute)
				q.Done(key)
			}
		}()
		q.Add("k")

		start := time.Now()
		d.Advance(5 * time.Minute)
		if got := time.Since(start); got != 5*time.Minute {
			t.Fatalf("Advance(5m) took %v of virtual time, want exactly 5m", got)
		}
	})
}

// logLivef logs only while t is live: the worker can outlive the test.
func logLivef(t *testing.T, format string, args ...any) {
	if t.Context().Err() == nil {
		t.Logf(format, args...)
	}
}

func counterConfigMap(n int) *unstructured.Unstructured {
	cm := testConfigMap("counter")
	cm.Object["data"] = map[string]any{"value": strconv.Itoa(n)}
	return cm
}

func TestAdvance_OutsideBubbleCallsFatal(t *testing.T) {
	ftb := &fakeTB{ctx: t.Context()}
	d := dsk.New(ftb)
	d.Advance(time.Hour) // must not sleep for real
	if !ftb.hasFatal() {
		t.Fatal("expected Fatal when Advance is called outside a synctest bubble")
	}
}

func TestAdvance_NegativeDurationCallsFatal(t *testing.T) {
	ftb := &fakeTB{ctx: t.Context()}
	d := dsk.New(ftb)
	d.Advance(-time.Second)
	if !ftb.hasFatal() {
		t.Fatal("expected Fatal for a negative duration")
	}
}
