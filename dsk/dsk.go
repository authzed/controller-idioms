//go:build dsk

package dsk

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

// TB is the subset of testing.TB that DSK requires. *testing.T, *testing.B,
// and *rapid.T all satisfy it. The full testing.TB interface is intentionally
// not required so that property-testing libraries whose T types implement only
// a narrower set of methods (e.g. pgregory.net/rapid) work without adaptation.
type TB interface {
	Context() context.Context
	Fatal(args ...any)
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
	Logf(format string, args ...any)
}

// logLivef logs through tb only while the test is live. testing cancels the
// test's Context just before Cleanup, and Logf after the test completes is
// illegal and races, so diagnostics from goroutines that can outlive the test
// go through here.
func logLivef(tb TB, format string, args ...any) {
	if tb.Context().Err() == nil {
		tb.Logf(format, args...)
	}
}

// helperMarker is an optional extension of TB. *testing.T implements it;
// rapid.T does not. DSK calls Helper() when available so that test failures
// are attributed to the call site rather than inside DSK itself.
type helperMarker interface {
	Helper()
}

// PendingEvent pairs a watch.Event with its destination.
// The dest, gvr, and id fields are unexported; callers access the event via the embedded watch.Event.
// PendingEvent values from Buffer() are valid inputs to Flush().
type PendingEvent struct {
	watch.Event
	dest    eventSink
	cluster string
	gvr     schema.GroupVersionResource
	id      uint64
}

// Cluster returns the name of the cluster the event came from: the name its
// client was given with InCluster, or "" for an unnamed client.
func (p PendingEvent) Cluster() string { return p.cluster }

// DSK is the simulation coordinator. Create one per test scenario with New().
type DSK struct {
	tb     TB
	engine *engine
	faults *faultSet
	// clusters maps each wrapped client to the cluster name it was given.
	clusters sync.Map
}

// ClientOption configures a client DSK wraps.
type ClientOption func(*clientConfig)

type clientConfig struct {
	cluster string
}

// InCluster names the cluster a client talks to. Clients given the same name
// are one cluster. Watches, handlers and expected events are kept apart per
// cluster, faults can be scoped to one (FaultBuilder.OnCluster), and Partition
// cuts one off. A client without a name is in cluster "".
func InCluster(name string) ClientOption {
	return func(c *clientConfig) { c.cluster = name }
}

func clientOptions(opts []ClientOption) clientConfig {
	var c clientConfig
	for _, o := range opts {
		o(&c)
	}
	return c
}

// clusterOf returns the cluster name client was wrapped with, or "".
func (d *DSK) clusterOf(client any) string {
	if v, ok := d.clusters.Load(client); ok {
		return v.(string)
	}
	return ""
}

// helperTB returns the underlying TB as a helperMarker, or a no-op one when
// the TB has no Helper method. An exported DSK method that can fail starts
// with d.helperTB().Helper(), which marks that method (not helperTB) as a
// test helper, so failure output points to the caller of the DSK method
// rather than inside DSK itself.
func (d *DSK) helperTB() helperMarker {
	if h, ok := d.tb.(helperMarker); ok {
		return h
	}
	return noHelper{}
}

type noHelper struct{}

func (noHelper) Helper() {}

// New creates a new DSK instance bound to the given test.
//
// tb is required: DSK uses tb.Context() for lifecycle management and tb.Fatal
// for error reporting, making the API error-free at the call site. This makes
// DSK intentionally test-only; there is no production-use path.
//
// tb must implement the DSK TB interface: Context(), Fatal(), and Fatalf().
// *testing.T, *testing.B, and *rapid.T (pgregory.net/rapid) all qualify.
//
// For controllers that cannot use WrapQueue (external or legacy code without
// access to the workqueue), cooperative tick completion is not currently
// supported. Use WrapQueue where possible; it is the only supported completion
// mechanism.
func New(tb TB, opts ...Option) *DSK {
	// Initialize tb.Context() and eagerly access its Done channel before any
	// testing/synctest bubble is entered. context.cancelCtx.Done() is lazily
	// initialized: the first call creates the underlying chan struct{}. If this
	// happens inside a synctest bubble, the channel becomes a "synctest channel"
	// and the runtime panics when it is later closed by the test cleanup from
	// outside the bubble. Calling Done() here ensures the channel is allocated
	// on the real heap before the bubble starts.
	_ = tb.Context().Done()
	eng := newEngine()
	eng.tb = tb
	eng.budget = defaultWaitBudget
	d := &DSK{
		tb:     tb,
		engine: eng,
		faults: newFaultSet(),
	}
	for _, o := range opts {
		o(d)
	}
	return d
}

// Option configures a DSK instance.
type Option func(*DSK)

// defaultWaitBudget is the wait budget of a DSK made without WithWaitBudget.
const defaultWaitBudget = 10 * time.Minute

// WithWaitBudget bounds each wait in DSK that can hang: for the watch events
// that writes owe, for informer handlers, for a tick's reconciles, and for
// queues to go idle. When a wait runs out of budget, DSK calls tb.Fatal with
// a message that names what is owed. Inside a testing/synctest bubble the
// budget is virtual time, so a wait that never completes fails at once rather
// than spinning until go test's -timeout. The default is 10 minutes. A budget
// of zero or less removes the bound.
func WithWaitBudget(d time.Duration) Option {
	return func(dsk *DSK) { dsk.engine.budget = d }
}

// WithFaults sets initial faults on the DSK instance.
func WithFaults(faults ...Fault) Option {
	return func(d *DSK) {
		for _, f := range faults {
			d.faults.add(f)
		}
	}
}

// Dynamic instruments a fake dynamic client so its watch events are buffered
// until Flush is called, and returns it. Writes, Apply included, still run
// through the fake's own reactors. For real HTTP clients use DynamicFromConfig.
//
// Dynamic captures the fake's reaction chain, as described at Typed.
func (d *DSK) Dynamic(underlying dynamic.Interface, opts ...ClientOption) dynamic.Interface {
	d.helperTB().Helper()
	if r, ok := underlying.(reactable); ok {
		cfg := clientOptions(opts)
		d.clusters.Store(underlying, cfg.cluster)
		installReactors(d.tb.Context(), r, d.engine, d.faults, d.tb, cfg.cluster)
		return underlying
	}
	d.tb.Fatalf("dsk: unsupported dynamic.Interface; for real clients use d.DynamicFromConfig(cfg)")
	return nil
}

// WrapInformer wraps inf so DSK tracks its event handlers, registering them
// under the cluster client was wrapped in, gvr, namespace and selector (nil or
// labels.Everything() match all). It has the signature of
// informers.InformerWrapper: pass it to informers.WithInformerWrapper so Tick
// and Flush wait for the handlers of every cache an informers.Set builds. For
// an informer built another way, call it directly on the informer before
// adding handlers.
func (d *DSK) WrapInformer(client dynamic.Interface, gvr schema.GroupVersionResource, namespace string, selector labels.Selector, inf cache.SharedIndexInformer) cache.SharedIndexInformer {
	return wrapInformer(d.engine, d.clusterOf(client), gvr, namespace, selector, inf)
}

// DynamicFromConfig creates a dynamic client from cfg with DSK watch buffering
// and write RV tracking. Use this for real Kubernetes clusters (envtest, kind).
// For fake clients, use Dynamic(fake).
func (d *DSK) DynamicFromConfig(cfg *rest.Config, opts ...ClientOption) (dynamic.Interface, error) {
	cc := clientOptions(opts)
	cfgCopy := rest.CopyConfig(cfg)
	cfgCopy.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &dskTransport{underlying: rt, engine: d.engine, faults: d.faults, tb: d.tb, cluster: cc.cluster}
	})
	client, err := dynamic.NewForConfig(cfgCopy)
	if err == nil {
		d.clusters.Store(client, cc.cluster)
	}
	return client, err
}

// Typed instruments a kubernetes.Interface for DSK watch buffering and write
// RV tracking.
//
// For fake clients (satisfying the reactable interface, e.g. *k8sfake.Clientset),
// a watch reactor and write observer are installed on the existing client.
// The original value is returned with reactors installed. No wrapper is needed
// because k8sfake.Clientset does not bypass reactors for Apply/ApplyStatus.
//
// Typed and Dynamic capture the fake's reaction chain. Add the fake's own
// reactors before the call:
//   - DSK copies the fake's reaction chain once, inside the call, and puts its
//     own reactor in front. DSK's reactor runs the faults, records the watch
//     events the write owes, and answers the action with the copied chain.
//   - A reactor prepended after the call runs in front of DSK's. If it
//     handles an action, DSK's faults and write expectations do not run for
//     that action. A watch reactor prepended after the call also bypasses
//     DSK's watch interception.
//   - A reactor appended after the call never runs: DSK's reactor answers
//     every action except a watch, with an error if no reactor in the copied
//     chain handles it.
//
// For real kubernetes clients, use TypedFromConfig instead.
func (d *DSK) Typed(underlying kubernetes.Interface, opts ...ClientOption) kubernetes.Interface {
	d.helperTB().Helper()
	if r, ok := underlying.(reactable); ok {
		cfg := clientOptions(opts)
		d.clusters.Store(underlying, cfg.cluster)
		installReactors(d.tb.Context(), r, d.engine, d.faults, d.tb, cfg.cluster)
		return underlying
	}
	d.tb.Fatalf("dsk: unsupported kubernetes.Interface; for real clients use d.TypedFromConfig(cfg)")
	return nil
}

// TypedFromConfig creates a typed Kubernetes client from cfg with DSK watch
// buffering and write RV tracking. Use this for real Kubernetes clusters
// (envtest, kind). For fake clients, use Typed(fake).
func (d *DSK) TypedFromConfig(cfg *rest.Config, opts ...ClientOption) (kubernetes.Interface, error) {
	cc := clientOptions(opts)
	cfgCopy := rest.CopyConfig(cfg)
	cfgCopy.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &dskTransport{underlying: rt, engine: d.engine, faults: d.faults, tb: d.tb, cluster: cc.cluster}
	})
	return kubernetes.NewForConfig(cfgCopy)
}

// NewRateLimitingQueue builds a rate-limiting work queue that DSK tracks
// exactly. It is the DSK counterpart of
// workqueue.NewTypedRateLimitingQueueWithConfig. Prefer it to WrapTypedQueue
// when the controller's queue can be built by the test.
//
// DSK builds the base queue, the delaying queue and the rate-limiting queue
// itself, so it sees every item enter the queue, including requeues that come
// due, and the delay of each AddRateLimited. A wrapped queue misses both.
//
// cfg.DelayingQueue and cfg.Clock must be nil: DSK builds the delaying queue,
// and its requeue deadlines use the time package clock (the bubble's clock
// inside a testing/synctest bubble). Register all controller queues before
// calling Tick or Flush.
func (d *DSK) NewRateLimitingQueue[T comparable](rl workqueue.TypedRateLimiter[T], cfg workqueue.TypedRateLimitingQueueConfig[T], opts ...QueueOption) workqueue.TypedRateLimitingInterface[T] {
	d.helperTB().Helper()
	if cfg.DelayingQueue != nil || cfg.Clock != nil {
		d.tb.Fatal("dsk: NewRateLimitingQueue requires cfg.DelayingQueue and cfg.Clock to be nil")
		return nil
	}
	q, t := newRateLimitingQueue(rl, cfg, opts)
	d.engine.registerQueue(t)
	return q
}

// WrapQueue wraps a work queue for cooperative tick completion.
// The returned queue is a drop-in replacement for the original.
// Register all controller queues before calling Tick or Flush.
//
// A wrapped queue cannot see the delay of an AddRateLimited requeue, or the
// moment that requeue enters the queue. Use NewRateLimitingQueue where the
// test can build the queue.
func (d *DSK) WrapQueue(q workqueue.RateLimitingInterface, opts ...QueueOption) workqueue.RateLimitingInterface { //nolint:staticcheck // WrapQueue is for controllers still on the untyped queue
	wq := newWrappedQueue[any](q, opts...)
	d.engine.registerQueue(wq.queueTracker)
	return wq
}

// WrapTypedQueue wraps a generic typed work queue for cooperative tick completion.
// Use this instead of WrapQueue when the controller uses
// workqueue.TypedRateLimitingInterface[T] directly (e.g. TypedRateLimitingInterface[string]).
// The returned queue is a drop-in replacement for the original. The limits
// of WrapQueue apply.
func (d *DSK) WrapTypedQueue[T comparable](q workqueue.TypedRateLimitingInterface[T], opts ...QueueOption) workqueue.TypedRateLimitingInterface[T] {
	wq := newWrappedQueue(q, opts...)
	d.engine.registerQueue(wq.queueTracker)
	return wq
}

// WaitForEvents blocks until at least n events are present in the buffer, or
// the test context is cancelled. Unlike Buffer, it does not require a preceding
// write operation to have set up pendingRVs tracking.
//
// WaitForEvents uses sync.Cond.Wait internally, which is durably blocking for
// testing/synctest. This makes it safe to call from within a synctest bubble
// when waiting for events driven by external I/O (e.g. HTTP watch responses)
// that would otherwise prevent synctest.Wait from returning.
func (d *DSK) WaitForEvents(n int) {
	d.helperTB().Helper()
	if err := d.engine.waitForBufferCount(d.tb.Context(), n); err != nil {
		d.tb.Fatal(err)
	}
}

// Buffer waits for any write-triggered watch events to arrive, then returns the
// full set of buffered events pending delivery. Returns plain []PendingEvent for
// easy filtering and use with property testing libraries such as pgregory.net/rapid.
//
// Events are in the order Tick delivers them. Each watch keeps the order its
// events arrived in, as an apiserver guarantees for one watch. Across watches,
// events follow resourceVersion: write order with the apiserver-semantics
// fake. An event sorts by its resourceVersion or by the sort position of the
// event before it on its watch, whichever is later; this matters for a delete
// event, which carries the object's last stored, older, resourceVersion. Events with a non-numeric or empty resourceVersion, and the events
// after them on the same watch, come last, in arrival order. Ties are in
// arrival order. Flush delivers events in the order it is given them.
func (d *DSK) Buffer() []PendingEvent {
	d.helperTB().Helper()
	if err := d.engine.waitForPendingRVs(d.tb.Context()); err != nil {
		d.tb.Fatal(err)
	}
	return d.snapshotEvents()
}

// snapshotEvents returns the buffered events in Buffer order.
func (d *DSK) snapshotEvents() []PendingEvent {
	raw := d.engine.snapshot()
	out := make([]PendingEvent, len(raw))
	for i, pe := range raw {
		out[i] = PendingEvent{Event: pe.event, dest: pe.dest, cluster: pe.cluster, gvr: pe.gvr, id: pe.id}
	}
	sortPendingEvents(out)
	return out
}

// sortPendingEvents orders events so that each watch keeps its arrival order
// and events on different watches follow resourceVersion.
//
// Walking the events in arrival order, each event's key is the larger of its
// numeric resourceVersion and the key of the previous event on the same
// watch. A delete carries the deleted object's last resourceVersion, which is
// lower than the RVs of writes before it; the key keeps it after them, where
// an apiserver sends it. An event with a non-numeric or empty
// resourceVersion, and every later event on its watch, sorts after all keyed
// events. Ties are broken by arrival; arrival ids are unique, so the order is
// total.
func sortPendingEvents(events []PendingEvent) {
	type keyed struct {
		ev      PendingEvent
		key     uint64
		numeric bool
	}
	ks := make([]keyed, len(events))
	for i, ev := range events {
		ks[i] = keyed{ev: ev}
	}
	slices.SortFunc(ks, func(a, b keyed) int { return cmp.Compare(a.ev.id, b.ev.id) })
	type tail struct {
		key        uint64
		nonNumeric bool
	}
	tails := make(map[WatchID]tail)
	for i := range ks {
		w := ks[i].ev.Watch()
		t := tails[w]
		if rv, ok := ks[i].ev.numericRV(); ok && !t.nonNumeric {
			t.key = max(t.key, rv)
			ks[i].key, ks[i].numeric = t.key, true
		} else {
			t.nonNumeric = true
		}
		tails[w] = t
	}
	slices.SortFunc(ks, func(a, b keyed) int {
		switch {
		case a.numeric && b.numeric:
			return cmp.Or(cmp.Compare(a.key, b.key), cmp.Compare(a.ev.id, b.ev.id))
		case a.numeric:
			return -1
		case b.numeric:
			return 1
		default:
			return cmp.Compare(a.ev.id, b.ev.id)
		}
	})
	for i, k := range ks {
		events[i] = k.ev
	}
}

// GVR returns the resource the event is for.
func (p PendingEvent) GVR() schema.GroupVersionResource { return p.gvr }

// ResourceVersion returns the resourceVersion of the event's object, or "" if
// it has none.
func (p PendingEvent) ResourceVersion() string {
	if p.Object == nil {
		return ""
	}
	m, err := meta.Accessor(p.Object)
	if err != nil {
		return ""
	}
	return m.GetResourceVersion()
}

// Watch returns the identity of the intercepted watch that delivers the event.
func (p PendingEvent) Watch() WatchID {
	if p.dest == nil {
		return 0
	}
	return p.dest.watchID()
}

func (p PendingEvent) numericRV() (uint64, bool) {
	n, err := strconv.ParseUint(p.ResourceVersion(), 10, 64)
	return n, err == nil
}

// Step flushes the first buffered event, in Buffer order, on its own and waits
// for the reconciles it triggers, as Flush does. It first waits for pending
// writes, as Tick does. It returns false, delivering nothing, when no event is
// buffered.
func (d *DSK) Step() bool {
	d.helperTB().Helper()
	events := d.Buffer()
	if len(events) == 0 {
		return false
	}
	d.Flush(events[:1])
	return true
}

// Flush delivers the given events to their watch streams and waits for all
// triggered reconciles to complete before returning.
//
// Flush waits for a queued item only while a worker drains that queue: the
// queue was registered with Drained, or a goroutine is parked in Get, holds an
// item, or took one during this Flush. With no worker, Flush returns with the
// items still queued, so a test can drain the queue by hand. Without Drained,
// a worker that has not yet reached its first Get when the handlers finish is
// not seen; TickUntilSteady still waits for its reconcile.
//
// events must be values returned by a prior call to Buffer(). Do not modify
// the Event.Object field of returned PendingEvent values — removal matching
// relies on object pointer identity, and re-constructing events bypasses that.
//
// Events are delivered in the order given; Buffer returns them in the order
// Tick uses (per-watch arrival order, then resourceVersion across watches).
// Use Flush to control which events are delivered and in what order.
// For simple cases, use Tick which flushes all buffered events.
func (d *DSK) Flush(events []PendingEvent) {
	d.helperTB().Helper()
	if err := d.flush(d.tb.Context(), events); err != nil {
		d.tb.Fatal(err)
	}
}

func (d *DSK) flush(ctx context.Context, events []PendingEvent) error {
	if len(events) > 0 && !d.engine.hasQueues() {
		d.tb.Logf("dsk: Flush called with %d event(s) but no queues are registered via NewRateLimitingQueue, WrapQueue or WrapTypedQueue — controller reconciles will not be tracked and Flush will return immediately after delivering events", len(events))
	}
	raw := make([]pendingEvent, len(events))
	for i, pe := range events {
		if pe.dest == nil || pe.id == 0 {
			return fmt.Errorf("dsk: Flush received a PendingEvent not returned by Buffer()")
		}
		raw[i] = pendingEvent{event: pe.Event, dest: pe.dest, cluster: pe.cluster, gvr: pe.gvr, id: pe.id}
	}
	d.engine.removeFromBuffer(raw)
	return d.engine.flush(ctx, raw)
}

// Tick flushes all currently buffered watch events and waits for all triggered
// reconciles to complete. Equivalent to Flush(d.Buffer()): events are delivered
// in Buffer order: each watch in arrival order, and resourceVersion order
// across watches.
func (d *DSK) Tick() {
	d.helperTB().Helper()
	if err := d.tick(d.tb.Context()); err != nil {
		d.tb.Fatal(err)
	}
}

func (d *DSK) tick(ctx context.Context) error {
	if err := d.engine.waitForPendingRVs(ctx); err != nil {
		return err
	}
	return d.flush(ctx, d.snapshotEvents())
}

// Ticks calls Tick n times.
func (d *DSK) Ticks(n int) {
	d.helperTB().Helper()
	for range n {
		d.Tick()
	}
}

// TickUntilSteady ticks up to n times, returning after the first tick where
// IsSteady is true. Calls tb.Fatal if steady state is not reached within n ticks.
//
// After each tick, TickUntilSteady waits until no registered queue owes work:
// every item added has been dequeued and is Done, including an item re-added
// while it was processing and an AddAfter requeue whose deadline has passed.
// So a controller that requeues once converges in a single tick rather than
// requiring n>1, and a reconcile that starts after the tick's window closes is
// still waited for. A queue with no worker draining it, and no Add or Get
// during the tick's window, is not waited on, so TickUntilSteady still
// exhausts its tick budget when the queue has stuck items that are never
// processed.
func (d *DSK) TickUntilSteady(n int) {
	d.helperTB().Helper()
	if n <= 0 {
		d.tb.Fatalf("dsk: TickUntilSteady requires n > 0, got %d", n)
		return
	}
	for range n {
		d.Tick()
		if err := d.engine.waitForQueuesIdle(d.tb.Context()); err != nil {
			d.tb.Fatal(err)
			return
		}
		// A reconcile's writes owe events that may not have arrived yet;
		// steadiness is judged once they have.
		if err := d.engine.waitForPendingRVs(d.tb.Context()); err != nil {
			d.tb.Fatal(err)
			return
		}
		if d.IsSteady() {
			return
		}
	}
	d.tb.Fatalf("controller did not reach steady state after %d ticks: %s", n, d.engine.unsteadiness())
}

// IsSteady returns true when the event buffer is empty and no registered queue
// owes work: nothing is queued or processing.
//
// IsSteady does not count delayed requeues that are not yet due: items
// requeued via AddAfter with a positive duration, or via AddRateLimited, wait
// in the delaying queue's heap where queue.Len() cannot see them. A controller
// can be steady now and still have a requeue due later. Use HasPendingRequeues
// to tell the two apart, and Advance to move virtual time forward so the
// requeue surfaces.
func (d *DSK) IsSteady() bool {
	return d.engine.isSteady()
}

// HasPendingRequeues reports whether any registered queue holds a delayed
// requeue that has not yet been dequeued: an AddAfter with a positive
// duration, or an AddRateLimited. Together with IsSteady it separates "steady"
// (IsSteady and !HasPendingRequeues) from "steady until a requeue fires"
// (IsSteady and HasPendingRequeues).
//
// A requeue with a known deadline is pending until its item is dequeued at or
// after that deadline. AddAfter always has one; AddRateLimited has one on a
// queue built by NewRateLimitingQueue. On a wrapped queue, an AddRateLimited
// requeue is pending until its item is next dequeued, because DSK cannot see
// the delay that the rate limiter picks. ShutDown clears all pending requeues
// for that queue.
func (d *DSK) HasPendingRequeues() bool {
	return d.engine.pendingRequeues().pending
}

// NextRequeue returns the time until the earliest requeue with a known
// deadline fires, measured on the current clock (the bubble's clock inside a
// testing/synctest bubble). ok is false when no requeue with a known
// deadline is pending.
// The duration is zero if the deadline has already passed.
//
// AddRateLimited requeues on a wrapped queue have no deadline that DSK can
// see, so they are not counted here; use NewRateLimitingQueue to count them.
// If HasPendingRequeues is true but NextRequeue returns false, call Advance
// with a duration that covers the rate limiter's delay.
//
// Pair it with Advance to move exactly to the next requeue:
//
//	if dur, ok := d.NextRequeue(); ok {
//		d.Advance(dur)
//	}
func (d *DSK) NextRequeue() (time.Duration, bool) {
	s := d.engine.pendingRequeues()
	if !s.hasNext {
		return 0, false
	}
	return max(time.Until(s.next), 0), true
}

// Advance moves virtual time forward by dur, stopping to settle the
// controllers at each requeue deadline on the way. It must be called from
// inside a testing/synctest bubble, and calls tb.Fatal otherwise.
//
// To settle, Advance ticks and waits for the queues to go idle, as one
// TickUntilSteady step does, and repeats until no watch event is buffered.
// The watch events of every reconcile are then delivered, and every reconcile
// has finished, including one that sleeps, provided it finishes within the
// wait budget (see WithWaitBudget); otherwise Advance calls tb.Fatal. After
// 100 rounds with events still buffered (a controller that writes on every
// event, forever) Advance calls tb.Fatal.
//
// Advance settles first. Then, while a known requeue deadline falls before
// the end of dur, it sleeps to that deadline with synctest.Sleep and settles.
// Then it sleeps to the end of dur and settles once more. The end is fixed
// when Advance starts, so virtual time that passes while settling counts
// against dur: Advance returns exactly dur after it started, unless a settle
// itself runs past that point. synctest.Sleep moves
// the bubble's clock, fires the timers that are due (including delayed
// requeues), and waits until every other goroutine in the bubble is durably
// blocked; controllers dequeue and reconcile the surfaced items during that
// wait. Because Advance settles at each deadline, each requeued reconcile
// reads a cache that holds the writes of the reconciles before it.
//
// Advance stops only at deadlines that DSK can see (see NextRequeue). An
// AddRateLimited requeue on a wrapped queue, or a timer the controller sets
// itself, fires during the sleep to the next stop, and its reconcile sees the
// cache as of the last settle. Call TickUntilSteady afterwards if the
// controller needs more ticks to settle.
//
// Bubble requirements:
//   - Call New with the bubble's t, inside synctest.Test. DSK's watch drain
//     goroutines select on tb.Context().Done(); a context from outside the
//     bubble is never durably blocking, and Advance would never return. (New
//     with an outer t is fine for Tick, Flush and WaitForEvents, but not here.)
//   - Create the work queues and start the controllers inside the bubble, so
//     their timers use the bubble's clock.
//   - Every goroutine in the bubble must eventually block durably. Network I/O
//     is not durably blocking, so Advance does not work with DynamicFromConfig
//     or TypedFromConfig while a watch is open. Use fake clients.
func (d *DSK) Advance(dur time.Duration) {
	d.helperTB().Helper()
	if dur < 0 {
		d.tb.Fatalf("dsk: Advance requires dur >= 0, got %v", dur)
		return
	}
	if !inBubble() {
		d.tb.Fatal("dsk: Advance must be called inside a testing/synctest bubble")
		return
	}
	// Measure against a fixed end, so virtual time that passes while
	// settling (a reconcile that sleeps) counts against dur.
	end := time.Now().Add(dur)
	if !d.settle() {
		return
	}
	for {
		remaining := max(time.Until(end), 0)
		// Deadlines already passed are not stops: a requeue that is due and
		// still undequeued after a settle has no worker to take it.
		next, ok := d.nextFutureRequeue()
		if !ok || next > remaining {
			synctest.Sleep(remaining)
			_ = d.settle() // settle has already called tb.Fatal on failure
			return
		}
		synctest.Sleep(next)
		if !d.settle() {
			return
		}
	}
}

// advanceSettleRounds bounds the ticks of one Advance settle.
const advanceSettleRounds = 100

// settle ticks and waits for the queues to go idle until no watch event is
// buffered. It reports false after calling tb.Fatal.
func (d *DSK) settle() bool {
	d.helperTB().Helper()
	ctx := d.tb.Context()
	for range advanceSettleRounds {
		if err := d.tick(ctx); err != nil {
			d.tb.Fatal(err)
			return false
		}
		if err := d.engine.waitForQueuesIdle(ctx); err != nil {
			d.tb.Fatal(err)
			return false
		}
		if err := d.engine.waitForPendingRVs(ctx); err != nil {
			d.tb.Fatal(err)
			return false
		}
		if d.engine.deliverableLen() == 0 {
			return true
		}
	}
	d.tb.Fatalf("dsk: Advance: events still buffered after %d ticks", advanceSettleRounds)
	return false
}

// nextFutureRequeue returns the time until the earliest known requeue
// deadline that has not yet passed.
func (d *DSK) nextFutureRequeue() (time.Duration, bool) {
	s := d.engine.pendingRequeues()
	if !s.hasFuture {
		return 0, false
	}
	return time.Until(s.future), true
}

// inBubble reports whether the calling goroutine is in a testing/synctest
// bubble. synctest.Wait panics outside a bubble; inside one it only waits for
// the other goroutines to block, which Advance does next anyway.
func inBubble() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	synctest.Wait()
	return true
}

// InjectFault adds a fault to the DSK instance. Returns a handle for removal.
func (d *DSK) InjectFault(f Fault) FaultHandle {
	return d.faults.add(f)
}

// RemoveFault removes a previously injected fault. Removing a Partition
// heals it: the next Tick delivers the events held during it.
func (d *DSK) RemoveFault(h FaultHandle) {
	d.faults.remove(h)
	d.engine.unhold(h)
}

// ClearFaults removes all active faults, healing every partition.
func (d *DSK) ClearFaults() {
	d.faults.clear()
	d.engine.unholdAll()
}

// Partition cuts cluster off from the clients DSK wraps for it, as a network
// partition would. Until RemoveFault(h) heals it:
//   - every request through those clients, reads and watches included,
//     fails with a connection-refused error (utilnet.IsConnectionRefused);
//   - watch events from cluster, such as those for writes another actor
//     makes to its fake, stay buffered: Tick, Step, Buffer, WaitForEvents
//     and IsSteady leave them out.
//
// After it heals, the next Tick delivers the held events in their original
// order.
//
// Two gaps: Flush delivers the events it is given, so a slice from a Buffer
// call made before Partition still delivers that cluster's events. And on
// the HTTP path (DynamicFromConfig, TypedFromConfig) only resource requests
// fail; discovery requests (/api, /apis) still reach the server.
func (d *DSK) Partition(cluster string) FaultHandle {
	h := d.faults.add(partitionFault(cluster))
	d.engine.hold(h, cluster)
	return h
}
