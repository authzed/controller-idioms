//go:build dsk

package dsk

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	kscheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/client/fake"
)

// loggingTB is a minimal TB implementation that captures Logf calls.
type loggingTB struct {
	logs []string
}

func (l *loggingTB) Context() context.Context { return context.Background() }
func (l *loggingTB) Fatal(...any)             {}
func (l *loggingTB) Fatalf(string, ...any)    {}
func (l *loggingTB) Errorf(string, ...any)    {}
func (l *loggingTB) Logf(format string, args ...any) {
	l.logs = append(l.logs, fmt.Sprintf(format, args...))
}

func TestDskSharedIndexInformer_RemoveEventHandler_UnregistersHandler(t *testing.T) {
	eng := ExportNewEngine()
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}

	si := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
	wrapped := ExportNewDskSharedIndexInformer(si, eng, gvr, "default", nil)

	reg, err := wrapped.AddEventHandler(cache.ResourceEventHandlerFuncs{})
	if err != nil {
		t.Fatal(err)
	}
	if count := ExportHandlerEntryCount(eng); count != 1 {
		t.Fatalf("expected 1 handler entry after AddEventHandler, got %d", count)
	}

	if err := wrapped.RemoveEventHandler(reg); err != nil {
		t.Fatal(err)
	}
	if count := ExportHandlerEntryCount(eng); count != 0 {
		t.Fatalf("expected 0 handler entries after RemoveEventHandler, got %d", count)
	}
}

func TestDskSharedIndexInformer_AddEventHandlerWithOptions_RegistersHandler(t *testing.T) {
	eng := ExportNewEngine()
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}

	si := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
	wrapped := ExportNewDskSharedIndexInformer(si, eng, gvr, "default", nil)

	_, err := wrapped.AddEventHandlerWithOptions(cache.ResourceEventHandlerFuncs{}, cache.HandlerOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if count := ExportHandlerEntryCount(eng); count != 1 {
		t.Fatalf("expected 1 handler entry after AddEventHandlerWithOptions, got %d", count)
	}
}

func TestEngine_BufferAndSnapshot(t *testing.T) {
	e := newEngine()
	cw := NewControlledWatch(t)

	ev := watch.Event{Type: watch.Added}
	e.addToBuffer(pendingEvent{event: ev, dest: cw})

	buf := e.snapshot()
	if len(buf) != 1 {
		t.Fatalf("expected 1 buffered event, got %d", len(buf))
	}
	if buf[0].event.Type != watch.Added {
		t.Fatalf("unexpected event type: %v", buf[0].event.Type)
	}
}

func TestEngine_RemoveFromBuffer(t *testing.T) {
	e := newEngine()
	cw := NewControlledWatch(t)

	ev1 := watch.Event{Type: watch.Added}
	ev2 := watch.Event{Type: watch.Modified}
	e.addToBuffer(pendingEvent{event: ev1, dest: cw})
	e.addToBuffer(pendingEvent{event: ev2, dest: cw})

	// Remove only ev1: use snapshot to obtain the ID-bearing pendingEvent.
	snap := e.snapshot()
	e.removeFromBuffer([]pendingEvent{snap[0]})

	buf := e.snapshot()
	if len(buf) != 1 {
		t.Fatalf("expected 1 buffered event after removal, got %d", len(buf))
	}
	if buf[0].event.Type != watch.Modified {
		t.Fatalf("unexpected remaining event type: %v", buf[0].event.Type)
	}
}

func TestEngine_SnapshotIsIsolated(t *testing.T) {
	e := newEngine()
	cw := NewControlledWatch(t)

	ev := watch.Event{Type: watch.Added}
	e.addToBuffer(pendingEvent{event: ev, dest: cw})

	snap := e.snapshot()
	if len(snap) != 1 {
		t.Fatalf("expected 1 event in snapshot, got %d", len(snap))
	}

	// Adding more events should not affect the snapshot
	e.addToBuffer(pendingEvent{event: watch.Event{Type: watch.Modified}, dest: cw})

	if len(snap) != 1 {
		t.Fatal("snapshot was mutated when buffer was modified")
	}
}

func TestEngine_HandlerTracking_IdleByDefault(t *testing.T) {
	e := ExportNewEngine()
	ctx := t.Context()
	if err := e.WaitForHandlersIdle(ctx); err != nil {
		t.Fatalf("expected handlers idle immediately: %v", err)
	}
}

func TestEngine_HandlerTracking_BlocksWhileInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := ExportNewEngine()
		e.HandlerStart()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() { done <- e.WaitForHandlersIdle(ctx) }()

		synctest.Wait() // goroutine settled in sync.Cond.Wait
		select {
		case err := <-done:
			t.Fatalf("expected WaitForHandlersIdle to block, got %v", err)
		default:
		}

		e.HandlerDone()
		synctest.Wait()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("expected nil after HandlerDone, got %v", err)
			}
		default:
			t.Fatal("expected WaitForHandlersIdle to unblock after HandlerDone")
		}
	})
}

func TestEngine_HandlerTracking_CancelContext(t *testing.T) {
	e := ExportNewEngine()

	e.HandlerStart()
	defer e.HandlerDone()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.WaitForHandlersIdle(ctx) }()

	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected context error, got nil")
		}
	case <-t.Context().Done():
		t.Fatal("expected WaitForHandlersIdle to return on cancel")
	}
}

func TestEngine_TrackedHandler_CountsCallbacks(t *testing.T) {
	e := ExportNewEngine()

	callCount := 0
	inner := cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { callCount++ },
	}
	wrapped := ExportTrackedHandler(inner, e)

	if atomic.LoadInt64(ExportInFlightHandlers(e)) != 0 {
		t.Fatal("expected 0 in-flight before any callback")
	}

	// Simulate synchronous invocation (as listener.run would do it).
	wrapped.OnAdd("obj", false)

	if callCount != 1 {
		t.Fatalf("expected inner handler called once, got %d", callCount)
	}
	if atomic.LoadInt64(ExportInFlightHandlers(e)) != 0 {
		t.Fatal("expected 0 in-flight after callback returns")
	}
}

func TestEngine_PendingCalls_BlocksWaitForHandlersIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := ExportNewEngine()
		gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}

		e.RegisterHandler(gvr, "default", nil)
		e.HandlerDoneCall() // no-op; pendingCalls still 0
		atomic.AddInt64(ExportPendingCalls(e), 1)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() { done <- e.WaitForHandlersIdle(ctx) }()

		synctest.Wait() // goroutine settled in sync.Cond.Wait
		select {
		case err := <-done:
			t.Fatalf("expected WaitForHandlersIdle to block, got %v", err)
		default:
		}

		e.HandlerDoneCall()
		synctest.Wait()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("expected nil after HandlerDoneCall, got %v", err)
			}
		default:
			t.Fatal("expected WaitForHandlersIdle to unblock after HandlerDoneCall")
		}
	})
}

func TestEngine_PendingCalls_SaturatingDecrement(t *testing.T) {
	// HandlerDoneCall with pendingCalls=0 should be a safe no-op, not go negative.
	e := ExportNewEngine()

	e.HandlerDoneCall() // pendingCalls=0 → no-op
	e.HandlerDoneCall()

	if v := atomic.LoadInt64(ExportPendingCalls(e)); v != 0 {
		t.Fatalf("expected pendingCalls=0, got %d", v)
	}
}

// TestEngine_PreExpectWrite_SelectorFiltering verifies that preExpectWrite only
// counts watches whose label selector matches the object's labels.
func TestEngine_PreExpectWrite_SelectorFiltering(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	selFoo, _ := labels.Parse("app=foo")
	selBar, _ := labels.Parse("app=bar")

	tests := []struct {
		name         string
		watchSel     labels.Selector
		objectLabels map[string]string
		expectCount  int
	}{
		{
			name:         "nil selector matches all labels",
			watchSel:     nil,
			objectLabels: map[string]string{"app": "foo"},
			expectCount:  1,
		},
		{
			name:         "matching selector counts the watch",
			watchSel:     selFoo,
			objectLabels: map[string]string{"app": "foo"},
			expectCount:  1,
		},
		{
			name:         "non-matching selector skips the watch",
			watchSel:     selBar,
			objectLabels: map[string]string{"app": "foo"},
			expectCount:  0,
		},
		{
			name:         "nil object labels disables filtering (conservative)",
			watchSel:     selFoo,
			objectLabels: nil,
			expectCount:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine()
			e.registerWatch("", gvr, "default", tt.watchSel)
			n := e.preExpectWrite("", "create", gvr, "default", tt.objectLabels)
			if n != tt.expectCount {
				t.Fatalf("preExpectWrite: got %d, want %d", n, tt.expectCount)
			}
		})
	}
}

// rvEvent returns a buffered watch event for gvr whose object carries rv.
func rvEvent(gvr schema.GroupVersionResource, rv string) pendingEvent {
	u := &unstructured.Unstructured{}
	u.SetResourceVersion(rv)
	return pendingEvent{event: watch.Event{Type: watch.Modified, Object: u}, gvr: gvr}
}

// assertNothingOwed fails unless waitForPendingRVs returns nil without blocking.
func assertNothingOwed(t *testing.T, e *engine) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		go func() { done <- e.waitForPendingRVs(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("waitForPendingRVs: %v", err)
			}
		default:
			t.Fatalf("waitForPendingRVs blocked: pendingRVs=%v pendingAnyEvent=%v", e.pendingRVs, e.pendingAnyEvent)
		}
	})
}

// TestEngine_EventBeforeSettleExpect covers a watch event that reaches the
// buffer before the write returns and settleExpect runs.
func TestEngine_EventBeforeSettleExpect(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	e := newEngine()
	e.registerWatch("", gvr, "", nil)

	preN := e.preExpectWrite("", "update", gvr, "default", nil)
	if preN != 1 {
		t.Fatalf("preExpectWrite: got %d, want 1", preN)
	}
	e.addToBuffer(rvEvent(gvr, "7"))
	e.settleExpect("", gvr, "7", 1, 1)

	assertNothingOwed(t, e)
	if len(e.early) != 0 {
		t.Fatalf("early not cleared on settle: %v", e.early)
	}
}

// TestEngine_SettleExpectExactBelowPre covers a write whose exact watch count
// is lower than the count pre-expected before the write.
func TestEngine_SettleExpectExactBelowPre(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	e := newEngine()
	e.registerWatch("", gvr, "", nil)
	e.registerWatch("", gvr, "", nil)

	preN := e.preExpectWrite("", "update", gvr, "default", nil)
	if preN != 2 {
		t.Fatalf("preExpectWrite: got %d, want 2", preN)
	}
	e.settleExpect("", gvr, "8", 2, 1)
	e.addToBuffer(rvEvent(gvr, "8"))

	assertNothingOwed(t, e)
}

// TestEngine_SettleExpectEmptyRV covers the plain fake, which assigns no
// resourceVersion: only the surplus preN-exactN is dropped, and the rest stays
// owed until RV-less events arrive.
func TestEngine_SettleExpectEmptyRV(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	e := newEngine()
	e.registerWatch("", gvr, "", nil)
	e.registerWatch("", gvr, "", nil)

	preN := e.preExpectWrite("", "update", gvr, "default", nil)
	e.settleExpect("", gvr, "", preN, 1)
	if got := e.pendingAnyEvent[clusterGVR{gvr: gvr}]; got != 1 {
		t.Fatalf("pendingAnyEvent after settle: got %d, want 1", got)
	}
	e.addToBuffer(rvEvent(gvr, ""))

	assertNothingOwed(t, e)
}

// TestEngine_EarlyNotRecordedOutsideWrites checks that events arriving while
// no write is in flight (for example from writes made outside DSK) do not
// accumulate early entries.
func TestEngine_EarlyNotRecordedOutsideWrites(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	e := newEngine()
	e.registerWatch("", gvr, "", nil)

	e.addToBuffer(rvEvent(gvr, "3"))
	if len(e.early) != 0 {
		t.Fatalf("early recorded with no write in flight: %v", e.early)
	}

	// An event recorded during a write but never settled by RV (the HTTP
	// transport path) is dropped once no write is in flight.
	preN := e.preExpectWrite("", "update", gvr, "default", nil)
	e.addToBuffer(rvEvent(gvr, "4"))
	e.settleExpect("", gvr, "", preN, preN)
	if len(e.early) != 0 {
		t.Fatalf("early not cleared after last write settled: %v", e.early)
	}
	assertNothingOwed(t, e)
}

// TestEngine_Flush_SelectorFiltering verifies that flush() only credits
// pendingCalls for handlers registered with the selector of the watch that
// delivers the event, whatever the event object's labels. If no handlers
// match, flush() must not block waiting for handler completion.
func TestEngine_Flush_SelectorFiltering(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	selFoo, _ := labels.Parse("app=foo")

	makeEvent := func(t *testing.T, watchSel labels.Selector, labelVal string) pendingEvent {
		cw := NewControlledWatch(t)
		key := newWatchKey("", gvr, "default", watchSel)
		cw.key = &key
		// Drain in background so Deliver doesn't block (unbuffered channel).
		go func() {
			for range cw.ResultChan() {
			}
		}()
		t.Cleanup(func() { cw.Stop() })
		obj := &unstructured.Unstructured{}
		obj.SetNamespace("default")
		obj.SetLabels(map[string]string{"app": labelVal})
		return pendingEvent{
			event: watch.Event{Type: watch.Added, Object: obj},
			dest:  cw,
			gvr:   gvr,
		}
	}

	t.Run("handler of another watch is not credited", func(t *testing.T) {
		e := newEngine()
		// Handler is on the app=foo informer; the event comes from a
		// watch on everything, though its object has app=foo.
		e.registerHandler("", gvr, "default", selFoo)

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		// flush must return immediately — no pendingCalls credited.
		if err := e.flush(ctx, []pendingEvent{makeEvent(t, nil, "foo")}); err != nil {
			t.Fatalf("flush: unexpected error (likely hung waiting for pendingCalls): %v", err)
		}
		if v := atomic.LoadInt64(ExportPendingCalls(e)); v != 0 {
			t.Fatalf("expected pendingCalls=0 after flush with non-matching selector, got %d", v)
		}
	})

	t.Run("handler of the delivering watch is credited", func(t *testing.T) {
		e := newEngine()
		// Handler and watch are both on app=foo; the object no longer
		// matches (a relabel-out DELETED), and the handler is still credited.
		e.registerHandler("", gvr, "default", selFoo)

		synctest.Test(t, func(t *testing.T) {
			// flush credits pendingCalls=1 before deliver; deliver to a
			// ControlledWatch does NOT call OnAdd (no reflector running), so
			// flush waits with pendingCalls at 1 until the debit below.
			ev := makeEvent(t, selFoo, "bar")
			done := make(chan error, 1)
			go func() { done <- e.flush(t.Context(), []pendingEvent{ev}) }()
			synctest.Wait()
			if v := atomic.LoadInt64(ExportPendingCalls(e)); v != 1 {
				t.Fatalf("pendingCalls while flush waits: got %d, want 1", v)
			}
			e.handlerDoneCall() // simulate handler completing
			if err := <-done; err != nil {
				t.Fatalf("flush: unexpected error: %v", err)
			}
		})
	})
}

// A second live watch with the key of one whose handlers are registered is
// logged: flush credits those handlers for both watches' events.
func TestEngine_RegisterWatch_LogsDuplicateKeyWithHandlers(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	selX, _ := labels.Parse("app=x")

	e := newEngine()
	ltb := &loggingTB{}
	e.tb = ltb
	e.registerWatch("", gvr, "default", selX)
	e.registerWatch("", gvr, "default", selX)
	if len(ltb.logs) != 0 {
		t.Fatalf("duplicate watches with no handlers: want no log, got %v", ltb.logs)
	}
	e.registerHandler("", gvr, "default", selX)
	e.registerWatch("", gvr, "default", nil)
	if len(ltb.logs) != 0 {
		t.Fatalf("watch with another key: want no log, got %v", ltb.logs)
	}
	e.registerWatch("", gvr, "default", selX)
	if len(ltb.logs) != 1 || !strings.Contains(ltb.logs[0], "app=x") {
		t.Fatalf("duplicate watch with handlers: want one log naming the key, got %v", ltb.logs)
	}
}

// An unseeded watch counts for an object's old labels only on delete.
func TestEngine_Receivers_UnseededWatch(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	selX, _ := labels.Parse("app=x")
	x := map[string]string{"app": "x"}

	e := newEngine()
	e.addWatch(watchEntry{gvrNSKey: gvrNSKey{gvr: gvr, ns: "default"}, sel: selX, unseeded: true})
	if n := e.receivers("", gvr, "default", x, nil, true, true); n != 0 {
		t.Fatalf("relabel out: got %d receivers, want 0", n)
	}
	if n := e.receivers("", gvr, "default", x, x, true, true); n != 1 {
		t.Fatalf("update that still matches: got %d receivers, want 1", n)
	}
	if n := e.receivers("", gvr, "default", x, nil, true, false); n != 1 {
		t.Fatalf("delete: got %d receivers, want 1", n)
	}
}

func TestEngine_UnregisterHandler_LogsWarningOnMiss(t *testing.T) {
	e := newEngine()
	ltb := &loggingTB{}
	e.tb = ltb
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	// Unregister with no prior registration — should log a warning.
	e.unregisterHandler("", gvr, "default", nil)
	if len(ltb.logs) == 0 {
		t.Fatal("expected warning log when unregisterHandler finds no matching entry")
	}
	if !strings.Contains(ltb.logs[0], "unregisterHandler") {
		t.Errorf("expected log to mention unregisterHandler, got %q", ltb.logs[0])
	}
}

// A write counts each live watch, and owes it an event. A watch that closes
// before its drain reads that event will never buffer it, so closing the
// watch must give up what the watch was owed: nothing else ever will.
func TestEngine_ClosedWatchOwesNothing(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	d := New(t, WithWaitBudget(time.Second))
	unread := &unreadFake{fakeClient: fake.NewClient(kscheme.Scheme, fake.WithAPIServerSemantics()).(fakeClient)}
	client := d.Dynamic(unread)
	cms := client.Resource(gvr).Namespace("default")

	w, err := cms.Watch(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	unread.watch.stoppedBy.Store(w.(*ControlledWatch))
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetName("a")
	if _, err := cms.Create(t.Context(), cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The create's event sits unread in the watch when it closes.
	<-unread.watch.draining
	w.Stop()

	if err := d.engine.waitForPendingRVs(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.Tick()
	if !d.IsSteady() {
		t.Fatalf("not steady after one Tick: %s", d.engine.unsteadiness())
	}
}

// fakeClient is the client/fake client as DSK sees it.
type fakeClient interface {
	dynamic.Interface
	reactable
	TestingFake() *k8stesting.Fake
	APIServerSemantics() bool
}

// unreadFake is a fake client with one watch, whose drain reads no event
// while the watch is open. When the watch stops, the events written to it
// are still in its channel: the drain stopped before it read them.
type unreadFake struct {
	fakeClient
	watch *unreadWatch
}

func (f *unreadFake) Tracker() k8stesting.ObjectTracker {
	return unreadTracker{ObjectTracker: f.fakeClient.Tracker(), fake: f}
}

type unreadTracker struct {
	k8stesting.ObjectTracker
	fake *unreadFake
}

func (u unreadTracker) Watch(gvr schema.GroupVersionResource, ns string, opts ...metav1.ListOptions) (watch.Interface, error) {
	w, err := u.ObjectTracker.Watch(gvr, ns, opts...)
	if err != nil {
		return nil, err
	}
	u.fake.watch = &unreadWatch{Interface: w, open: make(chan watch.Event), draining: make(chan struct{})}
	return u.fake.watch, nil
}

// unreadWatch hands out a channel that is never sent on until stoppedBy,
// the watch DSK gave the test, has stopped. Then it hands out the tracker's
// channel, with every event written meanwhile.
type unreadWatch struct {
	watch.Interface
	open      chan watch.Event
	stoppedBy atomic.Pointer[ControlledWatch]
	// draining is closed once the drain waits on open. DSK's watch reactor
	// reads ResultChan once to count the initial replay; the drain's first
	// select reads it next.
	draining chan struct{}
	reads    atomic.Int32
}

func (w *unreadWatch) ResultChan() <-chan watch.Event {
	if cw := w.stoppedBy.Load(); cw != nil {
		select {
		case <-cw.Done():
			return w.Interface.ResultChan()
		default:
		}
	}
	if w.reads.Add(1) == 2 {
		close(w.draining)
	}
	return w.open
}
