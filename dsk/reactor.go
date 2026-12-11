//go:build dsk

package dsk

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
)

// reactable is satisfied by any fake client whose reactor chain can be
// extended — *dynamicfake.FakeDynamicClient, *k8sfake.Clientset, and
// client/fake's *fakeDynamicClient all qualify.
type reactable interface {
	PrependWatchReactor(resource string, reaction k8stesting.WatchReactionFunc)
	PrependReactor(verb, resource string, reaction k8stesting.ReactionFunc)
	Tracker() k8stesting.ObjectTracker
}

// installReactors adds a universal watch interceptor and a write observer to
// fake. Every write, Apply included (fakes send it as an ApplyPatchType
// patch), reaches the write observer, which hands it on to the fake's own
// reactors.
func installReactors(ctx context.Context, fake reactable, e *engine, fs *faultSet, tb TB, cluster string) {
	tracker := fake.Tracker()
	// kinds maps a resource to the kind its list actions carry, so a selector
	// watch can list the tracker for its initial members.
	kinds := &sync.Map{}

	// Watch reactor: intercepts all Watch calls, returns a ControlledWatch.
	// Drains from the tracker's FakeWatcher so mutations still emit events.
	fake.PrependWatchReactor("*", func(action k8stesting.Action) (bool, watch.Interface, error) {
		wa, ok := action.(k8stesting.WatchAction)
		if !ok {
			return false, nil, nil
		}
		gvr := wa.GetResource()
		ns := wa.GetNamespace()
		// name is always "" for watch calls; OnName() selectors will not match watch faults.
		if err := fs.apply(ctx, cluster, "watch", gvr, ns, "", ""); err != nil {
			return true, nil, err
		}
		// Pass through ListOptions so the tracker can handle sendInitialEvents
		// (watchList protocol). Without this, the reflector's watchList never
		// receives the required BOOKMARK and the informer cache never syncs.
		var upstream watch.Interface
		var err error
		type listOptionsGetter interface {
			GetListOptions() metav1.ListOptions
		}
		lo, hasOpts := action.(listOptionsGetter)
		var opts metav1.ListOptions
		if hasOpts {
			opts = lo.GetListOptions()
		}
		// The tracker ignores label selectors on watches, so the drain filters
		// events by the selector as an apiserver does.
		sel, err := watchSelector(wa, opts, hasOpts)
		if err != nil {
			return true, nil, err
		}
		if hasOpts {
			upstream, err = tracker.Watch(gvr, ns, opts)
		} else {
			upstream, err = tracker.Watch(gvr, ns)
		}
		if err != nil {
			return true, nil, err
		}
		// A watch from a resourceVersion older than the store's (or with none)
		// first replays the objects since then: the tracker queues them before
		// Watch returns. No write counted this watch yet, so none of them is
		// owed; count them now, before interceptWatch registers the watch.
		replayed := len(upstream.ResultChan())
		f := newSelectorFilter(tracker, kinds, gvr, ns, sel, tb)
		return true, interceptWatch(ctx, upstream, replayed, e, cluster, gvr, ns, f, tb), nil
	})

	// Write observer: runs the faults, then answers the action with the
	// reactors the fake had before this one (so its own apply, patch and
	// apiserver handling still run), and records the returned RV so Tick and
	// Buffer can wait for the event.
	//
	// preExpectWrite is called BEFORE the write to avoid a race between
	// event arrival in drainUpstream and the subsequent settleExpect/cancelPreExpect call.
	chain := slices.Clone(reactionChain(fake))
	if len(chain) == 0 {
		tb.Logf("dsk: no reaction chain found on %T; writes use the plain object tracker", fake)
		chain = []k8stesting.Reactor{&k8stesting.SimpleReactor{Verb: "*", Resource: "*", Reaction: k8stesting.ObjectReaction(tracker)}}
	}
	sem, ok := fake.(interface{ APIServerSemantics() bool })
	noOps := ok && sem.APIServerSemantics()
	fake.PrependReactor("*", "*", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		verb := action.GetVerb()
		gvr := action.GetResource()
		ns := action.GetNamespace()
		name := actionName(action)
		if la, ok := action.(k8stesting.ListActionImpl); ok {
			kinds.Store(gvr, la.GetKind())
		}
		if err := fs.apply(ctx, cluster, verb, gvr, ns, name, action.GetSubresource()); err != nil {
			return true, nil, err
		}
		// Pre-increment pendingAnyEvent before the write so that the drain
		// goroutine cannot decrement before settleExpect/cancelPreExpect runs.
		// A create passes its object's labels so preExpectWrite can leave out
		// watches whose selector does not match. Other writes pass none: they
		// also reach watches that matched the object's old labels.
		var objectLabels map[string]string
		if verb == "create" {
			objectLabels = actionObjectLabels(action)
		}
		preN := e.preExpectWrite(cluster, verb, gvr, ns, objectLabels)
		var stored metav1.Object
		if preN > 0 {
			stored = storedObject(tracker, action, tb)
		}
		handled, obj, err := invokeChain(chain, action)
		if preN > 0 {
			settleWrite(e, cluster, verb, gvr, ns, stored, noOps, preN, handled, obj, err)
		}
		return handled, obj, err
	})
}

// settleWrite ends the expectation preExpectWrite opened for one write.
// stored is the object as the tracker held it before the write, or nil.
//
// The write sends one event to each watch receivers counts, from stored and
// the write's result (a delete has no result).
//
// With noOps (a client that reports APIServerSemantics), an update or patch
// whose result keeps stored's non-empty resourceVersion is a no-op: nothing was
// stored and no event is sent, so the expectation is cancelled. The plain
// object tracker never changes resourceVersions and sends an event for every
// write, so there every successful write is settled.
func settleWrite(e *engine, cluster, verb string, gvr schema.GroupVersionResource, ns string, stored metav1.Object, noOps bool, preN int, handled bool, obj k8sruntime.Object, err error) {
	if !handled || err != nil {
		e.cancelPreExpect(cluster, gvr, preN)
		return
	}
	hadOld := stored != nil
	var oldLabels map[string]string
	if hadOld {
		oldLabels = stored.GetLabels()
	}
	if mo, ok := obj.(metav1.Object); ok && verb != "delete" {
		rv := mo.GetResourceVersion()
		if noOps && hadOld && (verb == "update" || verb == "patch") && rv != "" && rv == stored.GetResourceVersion() {
			// A no-op: the store kept the object as it was and sends no event.
			e.cancelPreExpect(cluster, gvr, preN)
			return
		}
		exactN := min(preN, e.receivers(cluster, gvr, ns, oldLabels, mo.GetLabels(), hadOld, true))
		if mo.GetDeletionTimestamp() != nil && len(mo.GetFinalizers()) == 0 {
			// Removing the last finalizer of an object marked for deletion
			// stores it (MODIFIED) and then deletes it (DELETED), both at the
			// returned resourceVersion. The DELETED goes to the watches that
			// match the object as stored.
			exactN += e.receivers(cluster, gvr, ns, mo.GetLabels(), nil, true, false)
		}
		// Moves the count to RV-based tracking; with rv == "" it stays in
		// pendingAnyEvent.
		e.settleExpect(cluster, gvr, rv, preN, exactN)
		return
	}
	if verb == "delete" && hadOld {
		// A client with API server semantics keeps an object that has
		// finalizers: the delete marks it and returns it, which is a write
		// like an update (MODIFIED at the returned resourceVersion), or
		// returns it unchanged when it was already marked (no event).
		if mo, ok := obj.(metav1.Object); ok && mo.GetResourceVersion() != "" {
			rv := mo.GetResourceVersion()
			if rv == stored.GetResourceVersion() {
				e.cancelPreExpect(cluster, gvr, preN)
				return
			}
			exactN := min(preN, e.receivers(cluster, gvr, ns, oldLabels, mo.GetLabels(), hadOld, true))
			e.settleExpect(cluster, gvr, rv, preN, exactN)
			return
		}
	}
	if verb == "delete" {
		// A delete returns no object to take a resourceVersion from: the
		// count stays in pendingAnyEvent and is lowered when the DELETED
		// event arrives in drainUpstream.
		exactN := min(preN, e.receivers(cluster, gvr, ns, oldLabels, nil, hadOld, false))
		e.settleExpect(cluster, gvr, "", preN, exactN)
		return
	}
	// Unexpected: a non-delete verb succeeded but returned no object.
	// Cancel to avoid a permanent hang.
	e.cancelPreExpect(cluster, gvr, preN)
}

// reactionChain returns the reaction chain of a fake client DSK recognises,
// or nil. The reactor runs inside the fake's Invokes, which holds the fake's
// lock, so DSK calls these reactors directly instead of invoking the fake.
func reactionChain(x any) []k8stesting.Reactor {
	switch c := x.(type) {
	case *dynamicfake.FakeDynamicClient:
		return c.ReactionChain
	case *k8sfake.Clientset:
		return c.ReactionChain
	case interface{ TestingFake() *k8stesting.Fake }:
		return c.TestingFake().ReactionChain
	}
	return nil
}

// invokeChain runs action through chain as Fake.Invokes does: the first
// reactor that handles it answers. If none does, it answers with an error, so
// Fake.Invokes does not run the same reactors again behind DSK's.
func invokeChain(chain []k8stesting.Reactor, action k8stesting.Action) (bool, k8sruntime.Object, error) {
	for _, r := range chain {
		if !r.Handles(action) {
			continue
		}
		if handled, obj, err := r.React(action); handled {
			return true, obj, err
		}
	}
	return true, nil, fmt.Errorf("dsk: no reactor handled %s %s", action.GetVerb(), action.GetResource())
}

// actionName extracts the object name from an action if available.
func actionName(action k8stesting.Action) string {
	if na, ok := action.(interface{ GetName() string }); ok {
		return na.GetName()
	}
	return ""
}

// storedObject returns the object a write acts on, as the tracker holds it
// before the write, or nil if there is none.
func storedObject(tracker k8stesting.ObjectTracker, action k8stesting.Action, tb TB) metav1.Object {
	name := actionName(action)
	if og, ok := action.(interface{ GetObject() k8sruntime.Object }); ok && name == "" {
		if mo, ok := og.GetObject().(metav1.Object); ok {
			name = mo.GetName()
		}
	}
	if name == "" {
		// A create with generateName: nothing is stored under it yet.
		return nil
	}
	stored, err := tracker.Get(action.GetResource(), action.GetNamespace(), name)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logLivef(tb, "dsk: reading %s %s/%s before a write: %v", action.GetResource(), action.GetNamespace(), name, err)
		}
		return nil
	}
	mo, _ := stored.(metav1.Object)
	return mo
}

// actionObjectLabels returns the label map of the object in a create or update
// action, or nil for patch, delete, or actions without an accessible object.
func actionObjectLabels(action k8stesting.Action) map[string]string {
	type objectGetter interface {
		GetObject() k8sruntime.Object
	}
	if og, ok := action.(objectGetter); ok {
		if meta, ok := og.GetObject().(interface{ GetLabels() map[string]string }); ok {
			return meta.GetLabels()
		}
	}
	return nil
}

// watchSelector returns the label selector a watch was opened with, or nil if
// it selects everything. A selector that does not parse is a BadRequest, as
// from an apiserver.
func watchSelector(wa k8stesting.WatchAction, opts metav1.ListOptions, hasOpts bool) (labels.Selector, error) {
	var sel labels.Selector
	if hasOpts {
		if opts.LabelSelector != "" {
			parsed, err := labels.Parse(opts.LabelSelector)
			if err != nil {
				return nil, apierrors.NewBadRequest(err.Error())
			}
			sel = parsed
		}
	} else {
		sel = wa.GetWatchRestrictions().Labels
	}
	if sel == nil || sel.Empty() {
		return nil, nil
	}
	return sel, nil
}

// selectorFilter turns the tracker's unfiltered events into the events an
// apiserver sends a watch with a label selector. members holds the objects the
// watch has been told about, as it last saw them. Only the watch's drain
// goroutine uses it once the watch is open.
type selectorFilter struct {
	sel     labels.Selector
	members map[types.NamespacedName]k8sruntime.Object
	// unseeded is set when the tracker's objects could not be listed when
	// the watch opened, so members holds only what the watch was told since.
	unseeded bool
}

// entry returns the watch entry for a watch on gvr and ns filtered by f.
func (f *selectorFilter) entry(gvr schema.GroupVersionResource, ns string) watchEntry {
	we := watchEntry{gvrNSKey: gvrNSKey{gvr: gvr, ns: ns}}
	if f != nil {
		we.sel = f.sel
		we.unseeded = f.unseeded
	}
	return we
}

// newSelectorFilter returns a filter for a watch on sel, or nil if sel is nil.
// Its members are the tracker's objects that match sel when the watch opens.
// It lists them with the kind from an earlier list of gvr, or else the kind
// client-go's scheme has for gvr; with neither, the watch starts with none.
func newSelectorFilter(tracker k8stesting.ObjectTracker, kinds *sync.Map, gvr schema.GroupVersionResource, ns string, sel labels.Selector, tb TB) *selectorFilter {
	if sel == nil {
		return nil
	}
	f := &selectorFilter{sel: sel, members: make(map[types.NamespacedName]k8sruntime.Object)}
	const unseeded = "the watch starts with no objects; a change that takes an object it was not told about out of the selector sends it nothing, and Tick does not wait for one"
	gvk, ok := kindFor(kinds, gvr)
	if !ok {
		logLivef(tb, "dsk: no kind known for %s to list the watch on %q: %s", gvr, sel, unseeded)
		f.unseeded = true
		return f
	}
	list, err := tracker.List(gvr, gvk, ns)
	if err == nil {
		err = meta.EachListItem(list, func(obj k8sruntime.Object) error {
			mo, err := meta.Accessor(obj)
			if err != nil {
				return err
			}
			if sel.Matches(labels.Set(mo.GetLabels())) {
				f.members[types.NamespacedName{Namespace: mo.GetNamespace(), Name: mo.GetName()}] = obj.DeepCopyObject()
			}
			return nil
		})
	}
	if err != nil {
		logLivef(tb, "dsk: listing %s for the watch on %q: %v: %s", gvr, sel, err, unseeded)
		clear(f.members)
		f.unseeded = true
	}
	return f
}

// kindFor returns the kind of gvr's objects: the kind a list of gvr carried,
// or else the one kind client-go's scheme has for gvr.
func kindFor(kinds *sync.Map, gvr schema.GroupVersionResource) (schema.GroupVersionKind, bool) {
	if v, ok := kinds.Load(gvr); ok {
		return v.(schema.GroupVersionKind), true
	}
	var found []schema.GroupVersionKind
	for gvk := range scheme.Scheme.AllKnownTypes() {
		if gvk.GroupVersion() != gvr.GroupVersion() || strings.HasSuffix(gvk.Kind, "List") {
			continue
		}
		if plural, _ := meta.UnsafeGuessKindToResource(gvk); plural == gvr {
			found = append(found, gvk)
		}
	}
	if len(found) != 1 {
		return schema.GroupVersionKind{}, false
	}
	return found[0], true
}

// translate returns the event the watch gets for ev, and false if it gets none.
// ev's object is the object after the change, or for DELETED the object as it
// was. An object that stops matching leaves the watch with a DELETED that
// carries the object the watch last saw, with the change's resourceVersion.
func (f *selectorFilter) translate(ev watch.Event) (watch.Event, bool) {
	if f == nil {
		return ev, true
	}
	switch ev.Type {
	case watch.Added, watch.Modified, watch.Deleted:
	default:
		return ev, true
	}
	mo, err := meta.Accessor(ev.Object)
	if err != nil {
		return ev, true
	}
	key := types.NamespacedName{Namespace: mo.GetNamespace(), Name: mo.GetName()}
	last, wasIn := f.members[key]
	if ev.Type == watch.Deleted {
		delete(f.members, key)
		// The deleted object's labels are those it had: a non-member that
		// matches them was missed when the watch opened (no kind to list it
		// with), and the write that deleted it counted this watch.
		return ev, wasIn || f.sel.Matches(labels.Set(mo.GetLabels()))
	}
	matches := f.sel.Matches(labels.Set(mo.GetLabels()))
	if !matches {
		delete(f.members, key)
		if ev.Type == watch.Modified && wasIn {
			// As an apiserver does: the object the watch last saw, at the
			// resourceVersion of the change that took it out.
			// last is the filter's own copy, now out of members.
			if gm, err := meta.Accessor(last); err == nil {
				gm.SetResourceVersion(mo.GetResourceVersion())
				return watch.Event{Type: watch.Deleted, Object: last}, true
			}
			return watch.Event{Type: watch.Deleted, Object: ev.Object}, true
		}
		return ev, false
	}
	// A copy: the consumer may change the delivered object, e.g. in an
	// informer's transform.
	f.members[key] = ev.Object.DeepCopyObject()
	if ev.Type == watch.Modified && !wasIn {
		return watch.Event{Type: watch.Added, Object: ev.Object}, true
	}
	return ev, true
}

// interceptWatch wraps an upstream watch.Interface in a ControlledWatch and
// starts the drain goroutine. ns is the namespace this watch was opened for
// ("" means all namespaces / cluster-scoped). f filters the watch's events by
// its label selector; nil passes every event.
func interceptWatch(ctx context.Context, upstream watch.Interface, replayed int, e *engine, cluster string, gvr schema.GroupVersionResource, ns string, f *selectorFilter, tb TB) *ControlledWatch {
	cw := NewControlledWatch(tb)
	we := f.entry(gvr, ns)
	we.cluster = cluster
	key := newWatchKey(cluster, gvr, ns, we.sel)
	cw.key = &key
	e.addWatch(we)
	go drainUpstream(ctx, upstream, replayed, cw, e, we, f)
	return cw
}

// drainUpstream reads events from upstream, filters them through f, and
// appends them to the engine buffer. The first replayed events are the
// watch's initial replay, which no write owes. Stops when ctx is done, the
// upstream channel closes, or cw.Stop() is called.
func drainUpstream(ctx context.Context, upstream watch.Interface, replayed int, cw *ControlledWatch, e *engine, we watchEntry, f *selectorFilter) {
	gvr := we.gvr
	defer upstream.Stop()
	defer e.removeWatch(we, func() []pendingEvent { return unreadEvents(upstream, replayed, cw, we, f) })
	for {
		select {
		case <-ctx.Done():
			return
		case <-cw.Done():
			return
		case ev, ok := <-upstream.ResultChan():
			if !ok {
				return
			}
			unowed := replayed > 0
			if unowed {
				replayed--
			}
			if ev, ok = f.translate(ev); ok {
				e.addToBuffer(pendingEvent{event: ev, dest: cw, cluster: we.cluster, gvr: gvr, unowed: unowed})
			}
		}
	}
}

// unreadEvents returns the events left in upstream's channel once the drain
// has stopped reading it, filtered as the drain would have buffered them. The
// first replayed are the rest of the initial replay, which no write owes, and
// are left out. It does not wait: an event not yet in the channel is not
// counted.
func unreadEvents(upstream watch.Interface, replayed int, cw *ControlledWatch, we watchEntry, f *selectorFilter) []pendingEvent {
	var out []pendingEvent
	for {
		select {
		case ev, ok := <-upstream.ResultChan():
			if !ok {
				return out
			}
			if replayed > 0 {
				replayed--
				continue
			}
			if ev, ok = f.translate(ev); ok {
				out = append(out, pendingEvent{event: ev, dest: cw, cluster: we.cluster, gvr: we.gvr})
			}
		default:
			return out
		}
	}
}
