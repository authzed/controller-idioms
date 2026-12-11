//go:build dsk

package dsk

// Lock ordering (all code in this package must obey this to avoid deadlocks):
//
//	engine.mu → wrappedQueue.mu → workqueue.cond.L
//
// DSK's reactors run while the client-go testing.Fake holds its mutex, and the
// tracker sends watch events under its own mutex, so on the fake client path:
//
//	testing.Fake mu → engine.mu
//	testing.Fake mu → ObjectTracker mu
//
// Never call into the fake client or its tracker while holding engine.mu.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

// eventSink receives a watch event during Flush. Implemented by ControlledWatch
// (fake/channel path) and rawFrameSink (transport/HTTP path).
type eventSink interface {
	deliver(watch.Event)
	// registration returns the key the sink's watch was registered with, and
	// false for a sink no watch registered.
	registration() (watchKey, bool)
	// watchID returns the identity of the intercepted watch the sink belongs to.
	watchID() WatchID
}

// WatchID identifies one intercepted watch. It is unique per watch, even when
// two watches share a registration key.
type WatchID uint64

var lastWatchID atomic.Uint64

func newWatchID() WatchID { return WatchID(lastWatchID.Add(1)) }

// watchKey identifies the watches and handlers of one informer: its GVR,
// namespace and selectorString. flush credits an event to the handlers whose
// key is that of the watch delivering it.
type watchKey struct {
	gvrNSKey
	sel string
}

func newWatchKey(cluster string, gvr schema.GroupVersionResource, ns string, sel labels.Selector) watchKey {
	return watchKey{gvrNSKey: gvrNSKey{cluster: cluster, gvr: gvr, ns: ns}, sel: selectorString(sel)}
}

// pendingEvent is an internal type pairing a watch event with its destination.
// The dest field carries routing info for Flush; it is not exposed to callers.
type pendingEvent struct {
	event   watch.Event
	dest    eventSink
	cluster string
	gvr     schema.GroupVersionResource
	id      uint64 // unique ID assigned in addToBuffer; used for identity in removeFromBuffer
	// unowed marks a watch's initial replay: buffered, but not counted
	// against any write's expected events.
	unowed bool
}

// gvrNSKey identifies a watch or handler registration by cluster, GVR and
// namespace. cluster is the name a client was given with InCluster, "" when
// none. ns == "" means the watch covers all namespaces (cluster-scoped or
// all-namespace).
type gvrNSKey struct {
	cluster string
	gvr     schema.GroupVersionResource
	ns      string
}

// clusterGVR keys the RV-agnostic event counts: two clusters' writes to one
// GVR are owed separately.
type clusterGVR struct {
	cluster string
	gvr     schema.GroupVersionResource
}

// clusterRV keys RV-tracked event counts: every fake numbers its
// resourceVersions from the same start, so an RV alone is ambiguous across
// clusters.
type clusterRV struct {
	cluster string
	rv      string
}

// watchEntry records one active watch drain goroutine along with its label selector.
// sel is the label selector that filters events for this watch: the API server
// applies it on the transport path, and drainUpstream applies it on the fake
// client path. A nil selector means match-all.
type watchEntry struct {
	gvrNSKey
	sel labels.Selector
	// unseeded marks a selector watch whose initial members are unknown:
	// receivers does not count it for an object's old labels, except on delete.
	unseeded bool
}

// handlerEntry records one AddEventHandler registration on an informer.
// sel is the informer's label selector, the one its watch is opened with;
// nil means match-all.
type handlerEntry struct {
	gvrNSKey
	sel labels.Selector
	// owed counts the calls flush credited to this registration that it has
	// not made yet (guarded by engine.mu). A registration removed before
	// making them takes them off pendingCalls: they will never come.
	owed int64
}

// engine is the shared tick coordination state between client wrappers and queue wrappers.
// All fields are guarded by mu. pendingCond is broadcast whenever pendingRVs or
// pendingAnyEvent transitions to empty so waitForPendingRVs wakes promptly.
type engine struct {
	tb               TB // optional; used for diagnostic logging only
	mu               sync.Mutex
	pendingCond      *sync.Cond
	buffer           []pendingEvent
	queues           []tickableQueue
	watchEntries     []watchEntry           // active drain goroutines with their label selectors
	pendingRVs       map[clusterRV]int      // (cluster, RV) → remaining event arrivals expected
	pendingAnyEvent  map[clusterGVR]int     // (cluster, GVR) → events expected (RV-agnostic)
	inFlightHandlers int64                  // accessed atomically; counts in-progress AddEventHandler callbacks
	handlerEntries   []*handlerEntry        // AddEventHandler registrations with their label selectors
	pendingCalls     int64                  // accessed atomically; credited per expected handler call, debited on completion
	nextEventID      uint64                 // accessed atomically; monotonically increasing IDs for buffered events
	early            map[clusterRV]int      // (cluster, RV) → events that arrived before settleExpect ran for that RV
	writesInFlight   int                    // writes between preExpectWrite (n>0) and settleExpect/cancelPreExpect
	held             map[FaultHandle]string // partition fault → cluster whose events stay buffered
	// lastDelivery closes when the latest flush's delivery goroutine has
	// delivered its events. The next flush's goroutine waits for it, so a
	// watch sees events in flush order. nil before the first delivery.
	lastDelivery chan struct{}

	// budget bounds each wait that can hang; zero means no bound. Set once,
	// before any wait.
	budget time.Duration

	// afterCloseWindow, if set, runs in flush after every queue's window has
	// closed and before flush waits for the queues. Tests use it to schedule a
	// worker's Get at that point.
	afterCloseWindow func()
}

func newEngine() *engine {
	e := &engine{
		pendingRVs:      make(map[clusterRV]int),
		pendingAnyEvent: make(map[clusterGVR]int),
		early:           make(map[clusterRV]int),
	}
	e.pendingCond = sync.NewCond(&e.mu)
	return e
}

// selectorString returns a canonical string for a label selector for use in
// equality comparisons. Nil and labels.Everything() both return "" (match-all).
// labels.Nothing() returns "<nothing>" to avoid colliding with the match-all case.
// Requirements are sorted so that logically equivalent selectors with different
// requirement orderings produce the same string.
func selectorString(sel labels.Selector) string {
	if sel == nil {
		return ""
	}
	reqs, selectable := sel.Requirements()
	if !selectable {
		return "<nothing>"
	}
	strs := make([]string, len(reqs))
	for i := range reqs {
		strs[i] = reqs[i].String()
	}
	sort.Strings(strs)
	return strings.Join(strs, ",")
}

// handlerStart records that an AddEventHandler callback has begun executing.
// Must be paired with a handlerDone call.
func (e *engine) handlerStart() {
	atomic.AddInt64(&e.inFlightHandlers, 1)
}

// handlerDone records that an AddEventHandler callback has finished. When the
// count reaches zero it broadcasts on pendingCond so waitForHandlersIdle wakes.
// Acquires e.mu briefly to avoid a lost-wakeup race with waitForHandlersIdle.
func (e *engine) handlerDone() {
	if atomic.AddInt64(&e.inFlightHandlers, -1) == 0 {
		e.mu.Lock()
		e.pendingCond.Broadcast()
		e.mu.Unlock()
	}
}

// handlerDoneCall decrements pendingCalls by one when an AddEventHandler
// callback completes. It is a saturating decrement: if pendingCalls is already
// zero (e.g. for initial-list callbacks that fired before any tick), it is a
// no-op. Broadcasts on pendingCond when the count reaches zero so that
// waitForHandlersIdle can detect completion.
func (e *engine) handlerDoneCall() {
	for {
		old := atomic.LoadInt64(&e.pendingCalls)
		if old <= 0 {
			return // no outstanding credits — initial-list or spurious call
		}
		if atomic.CompareAndSwapInt64(&e.pendingCalls, old, old-1) {
			if old == 1 {
				e.mu.Lock()
				e.pendingCond.Broadcast()
				e.mu.Unlock()
			}
			return
		}
	}
}

// registerHandler records that an AddEventHandler call has been made on an
// informer watching (gvr, ns) with the given label selector, the one its watch
// is opened with. sel nil means match-all.
// This count is used by flush() to credit pendingCalls before delivering events,
// so waitForHandlersIdle can block until all handler invocations triggered by
// those events have completed.
func (e *engine) registerHandler(cluster string, gvr schema.GroupVersionResource, ns string, sel labels.Selector) *handlerEntry {
	e.mu.Lock()
	defer e.mu.Unlock()
	he := &handlerEntry{
		gvrNSKey: gvrNSKey{cluster: cluster, gvr: gvr, ns: ns},
		sel:      sel,
	}
	e.handlerEntries = append(e.handlerEntries, he)
	return he
}

// unregisterEntry removes the registration he and takes the calls it still
// owes off pendingCalls: a removed handler is not called.
func (e *engine) unregisterEntry(he *handlerEntry) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, entry := range e.handlerEntries {
		if entry == he {
			e.handlerEntries = append(e.handlerEntries[:i], e.handlerEntries[i+1:]...)
			break
		}
	}
	for ; he.owed > 0; he.owed-- {
		e.debitLocked()
	}
}

// debitLocked is handlerDoneCall's saturating decrement for a caller that
// holds e.mu.
func (e *engine) debitLocked() {
	for {
		old := atomic.LoadInt64(&e.pendingCalls)
		if old <= 0 {
			return
		}
		if atomic.CompareAndSwapInt64(&e.pendingCalls, old, old-1) {
			if old == 1 {
				e.pendingCond.Broadcast()
			}
			return
		}
	}
}

// paid records that a call of registration he returned, taking the call off
// pendingCalls if he owed one. A call he did not owe (its credit dropped when
// he was removed mid-call, or one flush never credited, such as the initial
// list) takes nothing off: the credit left belongs to another handler. A call
// of no registration (he nil) takes one off, saturating, as before handlers
// were tracked by registration.
func (e *engine) paid(he *handlerEntry) {
	if he == nil {
		e.handlerDoneCall()
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if he.owed > 0 {
		he.owed--
		e.debitLocked()
	}
}

// unregisterHandler removes the first handler entry matching (gvr, ns, sel).
// Called by dskSharedIndexInformer.RemoveEventHandler to keep handlerEntries
// in sync with the underlying informer's listener list. Callers must pass the
// same sel value that was passed to registerHandler.
func (e *engine) unregisterHandler(cluster string, gvr schema.GroupVersionResource, ns string, sel labels.Selector) {
	e.mu.Lock()
	defer e.mu.Unlock()
	selStr := selectorString(sel)
	for i, he := range e.handlerEntries {
		if he.cluster == cluster && he.gvr == gvr && he.ns == ns && selectorString(he.sel) == selStr {
			e.handlerEntries = append(e.handlerEntries[:i], e.handlerEntries[i+1:]...)
			for ; he.owed > 0; he.owed-- {
				e.debitLocked()
			}
			return
		}
	}
	if e.tb != nil {
		logLivef(e.tb, "dsk: unregisterHandler: no matching entry for gvr=%v ns=%s sel=%s — selector mismatch between registerHandler and unregisterHandler can cause Tick/Flush to hang", gvr, ns, selectorString(sel))
	}
}

// wakeOnCancel starts a goroutine that broadcasts on pendingCond when ctx is
// cancelled, so that callers blocked in pendingCond.Wait() can re-check
// ctx.Err() and return. The returned stop function must be called (typically
// via defer) to clean up the goroutine when the wait completes normally.
//
// Broadcasting without holding e.mu is safe: the waiter re-checks ctx.Err()
// immediately after waking, so a missed broadcast only causes one extra loop
// iteration rather than a lost cancellation.
func (e *engine) wakeOnCancel(ctx context.Context) (stop func()) {
	if ctx.Err() != nil {
		e.pendingCond.Broadcast()
		return func() {}
	}
	ch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			e.pendingCond.Broadcast()
		case <-ch:
		}
	}()
	return func() { close(ch) }
}

// budgetCtx returns ctx bounded by the wait budget, if one is set. Inside a
// testing/synctest bubble the budget is virtual time.
func (e *engine) budgetCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if e.budget <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, e.budget)
}

// budgetErr is the error of a wait whose budget context has ended. If ctx,
// the caller's context, has ended, it returns ctx's error. Otherwise the
// budget ran out, and it returns an error that names what the wait was owed.
func (e *engine) budgetErr(ctx context.Context, what, owed string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("dsk: waited %v for %s: %s", e.budget, what, owed)
}

// waitForHandlersIdle blocks until all in-flight AddEventHandler callbacks have
// returned AND all expected handler calls (credited via pendingCalls) have
// completed, or ctx is cancelled, or the wait budget runs out. Called by
// flush() after delivering events and before closing the tick window.
func (e *engine) waitForHandlersIdle(ctx context.Context) error {
	wctx, cancel := e.budgetCtx(ctx)
	defer cancel()
	defer e.wakeOnCancel(wctx)()

	e.mu.Lock()
	defer e.mu.Unlock()
	for atomic.LoadInt64(&e.inFlightHandlers) > 0 || atomic.LoadInt64(&e.pendingCalls) > 0 {
		if wctx.Err() != nil {
			return e.budgetErr(ctx, "informer event handlers", fmt.Sprintf("inFlightHandlers=%d pendingCalls=%d",
				atomic.LoadInt64(&e.inFlightHandlers), atomic.LoadInt64(&e.pendingCalls)))
		}
		e.pendingCond.Wait()
	}
	return ctx.Err()
}

// registerWatch records that a drain goroutine has started for the given GVR,
// namespace, and label selector. ns == "" means the watch covers all namespaces.
// sel nil means match-all (correct for the fake client path; also used when no
// labelSelector query parameter was present on the watch request).
func (e *engine) registerWatch(cluster string, gvr schema.GroupVersionResource, ns string, sel labels.Selector) {
	e.addWatch(watchEntry{gvrNSKey: gvrNSKey{cluster: cluster, gvr: gvr, ns: ns}, sel: sel})
}

// addWatch records an active watch. If another live watch has the same key and
// handlers are registered for it, it logs: flush credits those handlers once
// per event per watch, so Tick may wait for handler calls that never come.
func (e *engine) addWatch(we watchEntry) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := newWatchKey(we.cluster, we.gvr, we.ns, we.sel)
	if e.tb != nil && e.hasWatchLocked(key) && e.hasHandlersLocked(key) {
		logLivef(e.tb, "dsk: a second watch opened on %v ns=%q selector=%q while another is live and has handlers; flush credits those handlers for both watches' events, so Tick may wait for handler calls that never come", we.gvr, we.ns, key.sel)
	}
	e.watchEntries = append(e.watchEntries, we)
}

// hasWatchLocked reports whether a live watch has key. Caller holds e.mu.
func (e *engine) hasWatchLocked(key watchKey) bool {
	for _, we := range e.watchEntries {
		if newWatchKey(we.cluster, we.gvr, we.ns, we.sel) == key {
			return true
		}
	}
	return false
}

// hasHandlersLocked reports whether a handler is registered for key. Caller
// holds e.mu.
func (e *engine) hasHandlersLocked(key watchKey) bool {
	for _, he := range e.handlerEntries {
		if newWatchKey(he.cluster, he.gvr, he.ns, he.sel) == key {
			return true
		}
	}
	return false
}

// unregisterWatch records that a drain goroutine has exited for the given GVR,
// namespace, and label selector. Removes the first matching entry; the caller
// must pass the same sel value that was passed to registerWatch.
func (e *engine) unregisterWatch(cluster string, gvr schema.GroupVersionResource, ns string, sel labels.Selector) {
	e.removeWatch(watchEntry{gvrNSKey: gvrNSKey{cluster: cluster, gvr: gvr, ns: ns}, sel: sel}, nil)
}

// removeWatch removes the first entry with we's key and unseeded mark.
//
// unread, if not nil, returns the events the watch was sent but has not read.
// A write counted the watch for each of them, and the watch will never buffer
// them, so they are taken off what writes owe as if they had arrived.
// Otherwise Tick, Buffer and IsSteady would wait for them forever. unread runs
// under e.mu, as receivers does, so a write either finds the watch and its
// event is unread here, or does not count the watch at all.
//
// One under-count remains. If the watch closes while a write is in flight,
// after the write sent it its event but before receivers counted the
// watches, that event lands in early and receivers leaves this watch out:
// settleExpect then owes one event fewer than the other watches still get.
// Tick may return before a sibling watch's event arrives; a later Tick
// delivers it.
func (e *engine) removeWatch(we watchEntry, unread func() []pendingEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if unread != nil {
		for _, pe := range unread() {
			e.arrivedLocked(pe)
		}
	}
	key := newWatchKey(we.cluster, we.gvr, we.ns, we.sel)
	for i, cur := range e.watchEntries {
		if newWatchKey(cur.cluster, cur.gvr, cur.ns, cur.sel) == key && cur.unseeded == we.unseeded {
			e.watchEntries = append(e.watchEntries[:i], e.watchEntries[i+1:]...)
			return
		}
	}
}

// preExpectWrite atomically increments pendingAnyEvent[gvr] by the number of
// active watches that will receive an event for an object write in objectNS,
// BEFORE the write operation, so that addToBuffer cannot decrement before
// settleExpect runs. Returns the watch count N that was observed
// (0 if no watches or non-write verb). When N > 0 the caller must end the
// write with exactly one settleExpect or cancelPreExpect call, passing N, so
// that exactly the count that was added is removed, even if watchEntries
// changes in the interim.
//
// objectLabels is the label set of the object being written. It is used to
// filter watches whose label selector does not match the object, so that DSK
// does not wait for events that the API server will never send. A nil
// objectLabels disables label filtering: the count is then an upper bound,
// which settleExpect lowers to the exact count once the write has returned.
// Labels are only an upper bound for a create: an update or patch also sends
// an event to watches that matched the labels the object had before.
//
// An all-namespace watcher (ns=="") receives events for every object namespace.
// A namespace-specific watcher (ns=="foo") receives events only for that namespace.
func (e *engine) preExpectWrite(cluster, verb string, gvr schema.GroupVersionResource, objectNS string, objectLabels map[string]string) int {
	switch verb {
	case "create", "update", "patch", "delete":
	default:
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	filterByLabels := objectLabels != nil
	var ls labels.Set
	if filterByLabels {
		ls = labels.Set(objectLabels)
	}

	n := 0
	for _, we := range e.watchEntries {
		if we.cluster != cluster || we.gvr != gvr {
			continue
		}
		// Namespace matching: all-namespace watcher ("") matches all objects;
		// namespace-specific watcher matches only that namespace.
		if we.ns != "" && we.ns != objectNS {
			continue
		}
		// Selector matching: nil selector (match-all) always counts.
		// Non-nil selector is only checked when objectLabels is known; when
		// unknown (patch/delete), we conservatively count the watch.
		if filterByLabels && we.sel != nil && !we.sel.Matches(ls) {
			continue
		}
		n++
	}
	if n > 0 {
		e.pendingAnyEvent[clusterGVR{cluster, gvr}] += n
		e.writesInFlight++
	}
	return n
}

// receivers returns the number of active watches that get an event for one
// write of an object in ns, as an apiserver sends them: a watch whose selector
// matched the object before the write (hadOld, oldLabels) or matches it after
// (hasNew, newLabels) gets one event: ADDED, MODIFIED or DELETED. A nil
// selector matches everything.
//
// An unseeded watch may not know the object, so a change that takes it out of
// the selector may send nothing: the old labels count for it only on delete,
// where its drain sends the DELETED of any object whose labels match.
func (e *engine) receivers(cluster string, gvr schema.GroupVersionResource, ns string, oldLabels, newLabels map[string]string, hadOld, hasNew bool) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, we := range e.watchEntries {
		if we.cluster != cluster || we.gvr != gvr || (we.ns != "" && we.ns != ns) {
			continue
		}
		matches := func(ls map[string]string) bool {
			return we.sel == nil || we.sel.Matches(labels.Set(ls))
		}
		oldCounts := hadOld && (!we.unseeded || !hasNew)
		if (oldCounts && matches(oldLabels)) || (hasNew && matches(newLabels)) {
			n++
		}
	}
	return n
}

// settleExpect ends a write that preExpectWrite counted, once the write has
// succeeded. preN must be the value preExpectWrite returned; exactN is the
// number of watch events the write will actually produce. It is at most preN,
// except for a write that removes the last finalizer of an object marked for
// deletion, which sends each watch two events at rv; see settleWrite.
//
// With rv == "" (a store that assigns no resourceVersion) events stay tracked
// RV-agnostically in pendingAnyEvent; only the surplus preN-exactN is dropped.
//
// With rv != "" the count moves to pendingRVs[rv], which may exceed preN. Events for rv that reached
// addToBuffer before this call (the tracker sends them during the write) were
// recorded in early[rv] and already consumed pendingAnyEvent, so they are
// subtracted from both sides rather than owed again. early can include the
// event of a watch that closed before exactN was counted, which exactN then
// leaves out, so this owes one event too few; see removeWatch.
func (e *engine) settleExpect(cluster string, gvr schema.GroupVersionResource, rv string, preN, exactN int) {
	if preN <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	cg := clusterGVR{cluster, gvr}
	if rv == "" {
		e.decAnyEvent(cg, preN-exactN)
	} else {
		key := clusterRV{cluster, rv}
		arrived := e.early[key]
		delete(e.early, key)
		e.decAnyEvent(cg, preN-arrived)
		if owed := exactN - arrived; owed > 0 {
			e.pendingRVs[key] = owed
		}
	}
	e.endWrite()
}

// cancelPreExpect removes a pre-increment added by preExpectWrite when the
// write failed or was not handled by the reactor. n must be the value returned
// by the corresponding preExpectWrite call so that exactly the count that was
// pre-incremented is removed, regardless of any concurrent watch goroutine
// exits that may have changed watchCounts[gvr].
func (e *engine) cancelPreExpect(cluster string, gvr schema.GroupVersionResource, n int) {
	if n <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.decAnyEvent(clusterGVR{cluster, gvr}, n)
	e.endWrite()
}

// decAnyEvent lowers pendingAnyEvent[cg] by n, flooring at zero and deleting
// the entry when it reaches zero. Caller holds e.mu.
func (e *engine) decAnyEvent(cg clusterGVR, n int) {
	if n <= 0 {
		return
	}
	if cur := e.pendingAnyEvent[cg]; cur <= n {
		delete(e.pendingAnyEvent, cg)
	} else {
		e.pendingAnyEvent[cg] = cur - n
	}
}

// endWrite closes one write opened by preExpectWrite. When no write remains in
// flight, no settleExpect can still claim an early entry, so early is dropped:
// this bounds it against events nobody settles by RV (writes made outside DSK,
// the HTTP transport path, deletes). It also wakes waitForPendingRVs if nothing
// is owed. Caller holds e.mu.
func (e *engine) endWrite() {
	if e.writesInFlight > 0 {
		e.writesInFlight--
	}
	if e.writesInFlight == 0 {
		clear(e.early)
	}
	if len(e.pendingRVs)+len(e.pendingAnyEvent) == 0 {
		e.pendingCond.Broadcast()
	}
}

func (e *engine) addToBuffer(pe pendingEvent) {
	pe.id = atomic.AddUint64(&e.nextEventID, 1)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.buffer = append(e.buffer, pe)
	if !pe.unowed {
		e.arrivedLocked(pe)
	}
}

// arrivedLocked takes an owed event that arrived off what writes owe. Caller
// holds e.mu.
func (e *engine) arrivedLocked(pe pendingEvent) {
	// Decrement the arrival count for this RV; remove when all copies have arrived.
	// An event with no pendingRVs entry is counted against pendingAnyEvent below.
	if obj, ok := pe.event.Object.(interface{ GetResourceVersion() string }); ok {
		key := clusterRV{pe.cluster, obj.GetResourceVersion()}
		if n, tracked := e.pendingRVs[key]; tracked {
			if n <= 1 {
				delete(e.pendingRVs, key)
			} else {
				e.pendingRVs[key] = n - 1
			}
			e.broadcastIfIdle()
			return
		}
		// The event may belong to a write whose settleExpect has not run yet
		// (the tracker sends it during the write). Record it so settleExpect
		// does not owe it again. Only while a write is in flight: otherwise no
		// settleExpect can claim it.
		if key.rv != "" && e.writesInFlight > 0 {
			e.early[key]++
		}
	}
	// Decrement the RV-agnostic counter: pre-expected writes not yet settled,
	// and writes settled without an RV (e.g. the plain fake object tracker).
	if pe.gvr != (schema.GroupVersionResource{}) {
		cg := clusterGVR{pe.cluster, pe.gvr}
		if n := e.pendingAnyEvent[cg]; n > 0 {
			if n <= 1 {
				delete(e.pendingAnyEvent, cg)
			} else {
				e.pendingAnyEvent[cg] = n - 1
			}
		}
	}
	e.broadcastIfIdle()
}

// broadcastIfIdle wakes waitForPendingRVs when no event is owed. Caller holds e.mu.
func (e *engine) broadcastIfIdle() {
	if len(e.pendingRVs)+len(e.pendingAnyEvent) == 0 {
		e.pendingCond.Broadcast()
	}
}

// waitForBufferCount blocks until at least n events are in the buffer and not
// held by a partition (the events Buffer returns), or ctx is cancelled, or
// the wait budget runs out. sync.Cond.Wait is durably blocking for
// testing/synctest, so this is safe to call from within a synctest bubble.
// unhold and unholdAll broadcast, since healing can make held events count.
func (e *engine) waitForBufferCount(ctx context.Context, n int) error {
	wctx, cancel := e.budgetCtx(ctx)
	defer cancel()
	defer e.wakeOnCancel(wctx)()
	e.mu.Lock()
	defer e.mu.Unlock()
	for e.deliverableLenLocked() < n {
		if wctx.Err() != nil {
			return e.budgetErr(ctx, fmt.Sprintf("%d deliverable events", n), fmt.Sprintf("have %d", e.deliverableLenLocked()))
		}
		e.pendingCond.Wait()
	}
	return ctx.Err()
}

// waitForPendingRVs blocks until all tracked RVs and RV-agnostic event counts
// have arrived in the buffer, or ctx is cancelled, or the wait budget runs out.
func (e *engine) waitForPendingRVs(ctx context.Context) error {
	wctx, cancel := e.budgetCtx(ctx)
	defer cancel()
	defer e.wakeOnCancel(wctx)()
	e.mu.Lock()
	defer e.mu.Unlock()
	for len(e.pendingRVs)+len(e.pendingAnyEvent) > 0 {
		if wctx.Err() != nil {
			return e.budgetErr(ctx, "watch events", fmt.Sprintf("pendingRVs=%v pendingAnyEvent=%v", e.pendingRVs, e.pendingAnyEvent))
		}
		e.pendingCond.Wait()
	}
	return ctx.Err()
}

// deliverableLen returns the number of buffered events a Tick would deliver:
// events a partition holds are left out.
func (e *engine) deliverableLen() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deliverableLenLocked()
}

func (e *engine) deliverableLenLocked() int {
	n := 0
	for _, pe := range e.buffer {
		if !e.heldLocked(pe.cluster) {
			n++
		}
	}
	return n
}

// snapshot returns a copy of the buffered events that may be delivered:
// events from a partitioned cluster stay buffered until it heals.
func (e *engine) snapshot() []pendingEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]pendingEvent, 0, len(e.buffer))
	for _, pe := range e.buffer {
		if !e.heldLocked(pe.cluster) {
			out = append(out, pe)
		}
	}
	return out
}

// hold stops delivery of cluster's events until unhold(h). Several holds may
// name one cluster; it stays held while any of them remains.
func (e *engine) hold(h FaultHandle, cluster string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.held == nil {
		e.held = make(map[FaultHandle]string)
	}
	e.held[h] = cluster
}

// unhold ends hold h, if it is one; unholdAll ends every hold.
func (e *engine) unhold(h FaultHandle) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.held, h)
	e.pendingCond.Broadcast()
}

func (e *engine) unholdAll() {
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.held)
	e.pendingCond.Broadcast()
}

// heldLocked reports whether cluster is held. Caller holds e.mu.
func (e *engine) heldLocked(cluster string) bool {
	for _, c := range e.held {
		if c == cluster {
			return true
		}
	}
	return false
}

// removeFromBuffer removes the given events from the buffer by identity.
// Identity is defined as (dest pointer, event.Type, event.Object pointer).
// Two pendingEvents are identical if and only if they originated from the same
// addToBuffer call — callers should pass values taken from snapshot() rather
// than constructing new pendingEvent values.
//
// Each entry in flushed consumes exactly one matching buffer entry. This
// prevents over-removal when two buffer entries are structurally equal (same
// dest and same event value) — for example, if the same watch connection
// receives the same event twice — and only one copy was flushed.
func (e *engine) removeFromBuffer(flushed []pendingEvent) {
	if len(flushed) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// Build an id→count map so the outer loop is O(n) rather than O(n×m).
	// Counts handle the rare case where the same event ID appears multiple times.
	remove := make(map[uint64]int, len(flushed))
	for _, f := range flushed {
		remove[f.id]++
	}
	remaining := e.buffer[:0:0] // fresh backing array; prevents aliasing
	for _, be := range e.buffer {
		if remove[be.id] > 0 {
			remove[be.id]--
		} else {
			remaining = append(remaining, be)
		}
	}
	e.buffer = remaining
}

func (e *engine) registerQueue(q tickableQueue) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.queues = append(e.queues, q)
}

// hasQueues reports whether any queue wrappers have been registered via WrapQueue
// or WrapTypedQueue. Called by DSK.flush to warn when events are flushed without
// any queue tracking in place.
func (e *engine) hasQueues() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.queues) > 0
}

// flush delivers the given events to their watch channels, then waits for
// all registered queue wrappers to report tick completion.
//
// Before delivering, flush credits pendingCalls for each event based on the
// number of AddEventHandler registrations on the informer of the event's watch.
// This ensures waitForHandlersIdle blocks until all informer callbacks
// triggered by the delivered events have completed, even if the reflector
// goroutine hasn't started processing the event yet when waitForHandlersIdle
// is first called.
func (e *engine) flush(ctx context.Context, events []pendingEvent) error {
	e.mu.Lock()
	queues := make([]tickableQueue, len(e.queues))
	copy(queues, e.queues)

	// Credit pendingCalls before delivering so waitForHandlersIdle has a
	// non-zero count to block on even if the reflector hasn't consumed the
	// event from the watch channel yet.
	//
	// Each event is credited to the handlers of the informer whose watch
	// delivers it: those registered with the watch's GVR, namespace and
	// selector. The informer calls them whatever the event object's labels
	// are, e.g. for the DELETED of an object relabelled out of the selector.
	for _, pe := range events {
		key, ok := pe.dest.registration()
		if !ok {
			continue
		}
		n := 0
		for _, he := range e.handlerEntries {
			if newWatchKey(he.cluster, he.gvr, he.ns, he.sel) == key {
				he.owed++
				n++
			}
		}
		if n > 0 {
			atomic.AddInt64(&e.pendingCalls, int64(n))
		}
	}
	var prevDelivery, delivered chan struct{}
	if len(events) > 0 {
		prevDelivery, delivered = e.lastDelivery, make(chan struct{})
		e.lastDelivery = delivered
	}
	e.mu.Unlock()

	for _, q := range queues {
		q.beginTick()
	}

	// Deliver events in a background goroutine so that Tick/Flush can wait for
	// handler completion without the caller needing to run a concurrent consumer.
	// The channel is unbuffered: deliver blocks until the consumer (informer
	// reflector) reads. Running delivery off-thread lets Tick return before the
	// consumer has drained all events — this matches DSK's expected usage pattern
	// where the test calls Tick and then reads from ResultChan.
	// Events within a single flush are delivered in order, and a flush's
	// events after the previous flush's: a Tick can return before its
	// goroutine has delivered (nothing waits on a watch with no handlers), so
	// without the wait the next Tick's goroutine could deliver first, e.g. a
	// DELETED before the ADDED it follows.
	if len(events) > 0 {
		go func() {
			defer close(delivered)
			if prevDelivery != nil {
				<-prevDelivery
			}
			for _, pe := range events {
				pe.dest.deliver(pe.event)
			}
		}()
	}

	// Wait for all AddEventHandler callbacks to return (both in-flight and
	// those yet to start, tracked via pendingCalls) before closing the tick
	// window. This ensures every queue.Add() triggered by delivered events has
	// been made before we check for completion.
	if err := e.waitForHandlersIdle(ctx); err != nil {
		return err
	}

	// Close the Add() window on all queue wrappers.
	for _, q := range queues {
		q.closeWindow()
	}
	if e.afterCloseWindow != nil {
		e.afterCloseWindow()
	}

	// Wait for all queues to finish their tick.
	wctx, cancel := e.budgetCtx(ctx)
	defer cancel()
	for _, q := range queues {
		select {
		case <-q.doneCh():
		case <-wctx.Done():
			return e.budgetErr(ctx, "the tick's reconciles", describeQueues(queues, func(q tickableQueue) bool {
				select {
				case <-q.doneCh():
					return false
				default:
					return true
				}
			}))
		}
	}
	return nil
}

// describeQueues lists the queues for which owes reports true, with the items
// each owes, numbered in registration order.
func describeQueues(queues []tickableQueue, owes func(tickableQueue) bool) string {
	var parts []string
	for i, q := range queues {
		if owes(q) {
			parts = append(parts, fmt.Sprintf("[%d] %s", i, q.describe()))
		}
	}
	return strings.Join(parts, "; ")
}

// waitForQueuesIdle waits until no registered queue wrapper owes work, or ctx
// is cancelled, or the wait budget runs out. It skips a queue with no worker
// draining it and no Add or Get during the last tick's window, to avoid
// hanging on items that are never dequeued. See wrappedQueue.waitForIdle.
//
// Called by TickUntilSteady and Advance after each tick and before IsSteady.
// Not called from flush() directly, which allows tests that drain the queue
// manually after Tick() to proceed without blocking.
func (e *engine) waitForQueuesIdle(ctx context.Context) error {
	e.mu.Lock()
	queues := make([]tickableQueue, len(e.queues))
	copy(queues, e.queues)
	e.mu.Unlock()
	wctx, cancel := e.budgetCtx(ctx)
	defer cancel()
	for _, q := range queues {
		if q.waitForIdle(wctx) != nil {
			return e.budgetErr(ctx, "queues to go idle", describeQueues(queues, func(q tickableQueue) bool { return !q.isIdle() }))
		}
	}
	return nil
}

// isSteady acquires engine.mu then calls q.isIdle() per the lock ordering above.
//
// Note: Tick/Flush waits only for the reconciles of the tick (see
// wrappedQueue.checkDoneLocked), not for every queued item. IsSteady() is the
// authoritative check for full quiescence: the buffer is empty AND no queue
// owes work.
func (e *engine) isSteady() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.deliverableLenLocked() > 0 {
		return false
	}
	// An event a write owes has not arrived yet: it will need delivering.
	if len(e.pendingRVs)+len(e.pendingAnyEvent) > 0 {
		return false
	}
	for _, q := range e.queues {
		if !q.isIdle() {
			return false
		}
	}
	return true
}

// unsteadiness describes what keeps the engine from being steady.
func (e *engine) unsteadiness() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	busy := describeQueues(e.queues, func(q tickableQueue) bool { return !q.isIdle() })
	return fmt.Sprintf("deliverable=%d pendingRVs=%v pendingAnyEvent=%v busy queues=%s",
		e.deliverableLenLocked(), e.pendingRVs, e.pendingAnyEvent, busy)
}

// pendingRequeues merges the delayed-requeue status of all registered queues.
// Acquires engine.mu then each queue's mu, per the lock ordering above.
func (e *engine) pendingRequeues() requeueStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	var s requeueStatus
	for _, q := range e.queues {
		s = s.merge(q.pendingRequeues())
	}
	return s
}
