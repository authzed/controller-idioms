//go:build dsk

package dsk

import (
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/client-go/util/workqueue"
)

func TestWrappedQueue_CooperativeCompletion(t *testing.T) {
	underlying := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
	defer underlying.ShutDown()

	wq := newWrappedQueue[any](underlying)

	wq.beginTick()

	// Simulate informer calling Add during tick window
	wq.Add("key1")

	// Get during open window so item is tracked in inFlight
	item, _ := wq.Get()
	if item != "key1" {
		t.Fatalf("expected key1, got %v", item)
	}

	// Close the window
	wq.closeWindow()

	// Before Done, tick should not be complete (item still in flight)
	select {
	case <-wq.doneCh():
		t.Fatal("expected tick not complete before Done")
	default:
	}

	wq.Done(item)

	// After Done, tick should be complete
	select {
	case <-wq.doneCh():
	case <-t.Context().Done():
		t.Fatal("expected tick to complete after Done")
	}
}

func TestWrappedQueue_RequeueNotTracked(t *testing.T) {
	underlying := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
	defer underlying.ShutDown()

	wq := newWrappedQueue[any](underlying)

	wq.beginTick()
	wq.Add("key1")
	wq.closeWindow()

	item, _ := wq.Get()
	// Simulate controller requeueing the key
	wq.AddRateLimited(item)
	wq.Done(item)

	// Tick should complete — the requeue is not counted
	select {
	case <-wq.doneCh():
	case <-t.Context().Done():
		t.Fatal("expected tick to complete even with pending requeue")
	}
}

func TestWrappedQueue_EmptyTickCompletes(t *testing.T) {
	underlying := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
	defer underlying.ShutDown()

	wq := newWrappedQueue[any](underlying)

	wq.beginTick()
	// No Add() calls — nothing to wait for
	wq.closeWindow()

	select {
	case <-wq.doneCh():
	case <-t.Context().Done():
		t.Fatal("expected empty tick to complete immediately")
	}
}

func TestWrappedQueue_IsIdle_WithItemInUnderlyingQueue(t *testing.T) {
	underlying := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
	defer underlying.ShutDown()

	wq := newWrappedQueue[any](underlying)

	// Add directly to the underlying queue (bypassing the wrapped Add) to
	// simulate an item that has already cleared the rate limiter and is
	// sitting in the FIFO ready to be Get'd. Using wq.AddRateLimited would
	// introduce timing sensitivity from the rate-limiter delay.
	underlying.Add("key1")

	if wq.isIdle() {
		t.Fatal("expected non-idle: item is in underlying queue, waiting to be Get'd")
	}

	item, _ := wq.Get()
	wq.Done(item)

	if !wq.isIdle() {
		t.Fatal("expected idle after item processed")
	}
}

func TestWrappedQueue_IsIdle(t *testing.T) {
	underlying := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
	defer underlying.ShutDown()

	wq := newWrappedQueue[any](underlying)
	if !wq.isIdle() {
		t.Fatal("expected idle queue to be idle")
	}

	wq.beginTick()
	wq.Add("key1")
	// Keep window open during Get() so item is tracked in inFlight
	item, _ := wq.Get()
	if wq.isIdle() {
		t.Fatal("expected non-idle queue during inflight reconcile")
	}
	wq.Done(item)
	if !wq.isIdle() {
		t.Fatal("expected idle queue after Done")
	}
}

// An item added again while it is processing is owed a second reconcile.
func TestWrappedQueue_ReAddWhileProcessingIsOwed(t *testing.T) {
	wq := newWrappedQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]()))
	defer wq.ShutDown()

	wq.Add("key1")
	item, _ := wq.Get()
	wq.Add("key1")
	wq.Done(item)
	if wq.isIdle() {
		t.Fatal("expected non-idle: key1 was re-added while processing")
	}
	item, _ = wq.Get()
	if wq.isIdle() {
		t.Fatal("expected non-idle during the second reconcile")
	}
	wq.Done(item)
	if !wq.isIdle() {
		t.Fatal("expected idle after the second reconcile")
	}
}

// With a worker draining the queue, the tick stays open for the second
// reconcile of an item re-added while processing.
func TestWrappedQueue_TickWaitsForReAddWhileProcessing(t *testing.T) {
	wq := newWrappedQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]()))
	defer wq.ShutDown()

	wq.beginTick()
	wq.Add("key1")
	item, _ := wq.Get()
	wq.Add("key1")
	wq.closeWindow()
	wq.Done(item)
	select {
	case <-wq.doneCh():
		t.Fatal("expected tick open: key1 is queued and a worker is draining the queue")
	default:
	}
	item, _ = wq.Get()
	wq.Done(item)
	select {
	case <-wq.doneCh():
	default:
		t.Fatal("expected tick complete after the second reconcile")
	}
}

// AddAfter with a non-positive duration is an Add.
func TestWrappedQueue_AddAfterZeroIsOwed(t *testing.T) {
	wq := newWrappedQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]()))
	defer wq.ShutDown()

	wq.beginTick()
	wq.AddAfter("key1", 0)
	wq.mu.Lock()
	_, queued := wq.queued["key1"]
	active := wq.active
	wq.mu.Unlock()
	if !queued || !active {
		t.Fatalf("expected AddAfter(0) recorded as an Add: queued=%v active=%v", queued, active)
	}
	item, _ := wq.Get()
	wq.Done(item)
	if !wq.isIdle() {
		t.Fatal("expected idle after Done")
	}
}

// Between the underlying Get returning a rate-limited requeue and the tracker
// recording it, a wrapped queue cannot see the item: this is the gap that
// NewRateLimitingQueue closes.
func TestQueue_RateLimitedRequeueBetweenGetAndRecord(t *testing.T) {
	cases := map[string]struct {
		build    func() (workqueue.TypedRateLimitingInterface[string], *queueTracker[string])
		wantIdle bool
	}{
		"wrapped": {
			build: func() (workqueue.TypedRateLimitingInterface[string], *queueTracker[string]) {
				wq := newWrappedQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()))
				return wq, wq.queueTracker
			},
			wantIdle: true,
		},
		"built": {
			build: func() (workqueue.TypedRateLimitingInterface[string], *queueTracker[string]) {
				return newRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{}, nil)
			},
			wantIdle: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, tr := tc.build()
				defer q.ShutDown()

				q.AddRateLimited("a")
				time.Sleep(time.Second) // past the limiter's first delay
				if tr.isIdle() {
					t.Fatal("expected non-idle: the requeue is in the queue")
				}
				var idle bool
				tr.afterGet = func() { idle = tr.isIdle() }
				item, _ := q.Get()
				if idle != tc.wantIdle {
					t.Fatalf("isIdle between Get and record: got %v, want %v", idle, tc.wantIdle)
				}
				q.Done(item)
				if !tr.isIdle() {
					t.Fatal("expected idle after Done")
				}
			})
		})
	}
}

// A queue built by NewRateLimitingQueue knows each AddRateLimited deadline.
func TestBuiltQueue_RateLimitedRequeueHasDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q, tr := newRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{}, nil)
		defer q.ShutDown()

		q.AddRateLimited("a")
		s := tr.pendingRequeues()
		// The default controller rate limiter's first delay is 5ms.
		if !s.pending || !s.hasNext || time.Until(s.next) != 5*time.Millisecond {
			t.Fatalf("got %+v, want a pending requeue due in 5ms", s)
		}
		time.Sleep(5 * time.Millisecond)
		synctest.Wait()
		if tr.isIdle() {
			t.Fatal("expected non-idle: the requeue came due")
		}
		item, _ := q.Get()
		q.Done(item)
		if !tr.isIdle() || tr.pendingRequeues().pending {
			t.Fatal("expected idle with no pending requeues")
		}
	})
}

// The underlying queue drops Adds after ShutDown, so the ledger does too.
func TestWrappedQueue_AddAfterShutDownIsNotOwed(t *testing.T) {
	wq := newWrappedQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]()))
	wq.Add("key1")
	wq.ShutDown()
	wq.Add("key2")
	wq.AddAfter("key3", time.Hour)
	if !wq.isIdle() {
		t.Fatal("expected idle: a shut-down queue owes no work")
	}
	if wq.pendingRequeues().pending {
		t.Fatal("expected no pending requeues after ShutDown")
	}
}
