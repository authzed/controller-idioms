package modeltest

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/authzed/controller-idioms/idiomtest"
	"github.com/authzed/controller-idioms/state"
)

// pipelines associates a Fixture with the pipeline Check built for it, so
// the builtin invariants -- which only receive a Fixture, matching
// Invariant.Check's signature -- can drive reconcile passes of their own.
// Check populates this once per rapid run; a standalone unit test of a
// builtin invariant populates it directly via registerPipeline.
var pipelines sync.Map // *idiomtest.Fixture -> pipeline

// pipeline is the steps under test plus each pass's cache settle timeout.
type pipeline struct {
	steps         []state.NewStep
	settleTimeout time.Duration
}

// registerPipeline associates steps with f using the default settle timeout.
func registerPipeline(f *idiomtest.Fixture, steps []state.NewStep) {
	registerPipelineWithTimeout(f, steps, defaultSettleTimeout)
}

func registerPipelineWithTimeout(f *idiomtest.Fixture, steps []state.NewStep, settleTimeout time.Duration) {
	pipelines.Store(f, pipeline{steps: steps, settleTimeout: settleTimeout})
}

func unregisterPipeline(f *idiomtest.Fixture) {
	pipelines.Delete(f)
}

// pipelineFor returns the pipeline registered for f, or an error describing
// that none was -- which only happens when a builtin invariant is used
// directly against a Fixture Check (or registerPipeline) never saw.
func pipelineFor(f *idiomtest.Fixture) (pipeline, error) {
	v, ok := pipelines.Load(f)
	if !ok {
		return pipeline{}, fmt.Errorf("modeltest: no pipeline registered for this fixture; the builtin invariants run only inside Check")
	}
	return v.(pipeline), nil
}

// writeVerbs are the client-go verbs Actions reports for a call that
// mutates cluster state, as opposed to a read.
var writeVerbs = map[string]bool{
	"create":           true,
	"update":           true,
	"patch":            true,
	"delete":           true,
	"deletecollection": true,
}

// writeActionCount returns the number of write-verb actions recorded
// against f.Client() so far.
//
// This alone undercounts: the fake dynamic client's server-side apply path
// (Resource.Apply, which component.Managed and friends write through) never
// calls through the recording Fake, so an Apply never shows up here. See
// writeState, which pairs this with a live content digest to catch it.
func writeActionCount(f *idiomtest.Fixture) int {
	n := 0
	for _, a := range f.Actions() {
		if writeVerbs[a.GetVerb()] {
			n++
		}
	}
	return n
}

// listedGVRs returns the distinct GroupVersionResources f has issued a list
// or watch action against -- in practice, every GVR any Cache or
// NewResource call built against f has watched, discovered from the
// actions their informers' initial list+watch issue rather than from any
// GVR bookkeeping of our own.
func listedGVRs(f *idiomtest.Fixture) []schema.GroupVersionResource {
	seen := make(map[schema.GroupVersionResource]bool)
	var out []schema.GroupVersionResource
	for _, a := range f.Actions() {
		if a.GetVerb() != "list" && a.GetVerb() != "watch" {
			continue
		}
		gvr := a.GetResource()
		if seen[gvr] {
			continue
		}
		seen[gvr] = true
		out = append(out, gvr)
	}
	return out
}

// liveContentDigest returns a deterministic string capturing every object
// (across every GVR listedGVRs finds) as the live fake client sees it right
// now -- a direct client List, not a Cache read, so it is never stale the
// way an informer's store can be. It changes whenever any object in scope
// is created, updated, patched, applied, or deleted, which is what makes it
// a write detector that also catches server-side apply: fmt's %v formats a
// map with its keys sorted, so two structurally identical
// unstructured.Unstructured.Object values always format identically
// regardless of map iteration order.
//
// Server-side bookkeeping the apiserver rewrites on every write --
// metadata.managedFields (whose per-manager time field moves on every
// apply, even a content-identical one) and metadata.resourceVersion -- is
// stripped before formatting, so a force-apply of already-converged content
// reads as the no-op it semantically is rather than as a write.
//
// Caveat: stripping managedFields is a content digest, not an ownership
// digest -- a write that only transfers field ownership between managers
// (e.g. a field manager rename) without changing any other content reads as
// converged here even though the apiserver did record a change.
func liveContentDigest(f *idiomtest.Fixture) string {
	var sb strings.Builder
	for _, gvr := range listedGVRs(f) {
		list, err := f.Client().Resource(gvr).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			continue
		}
		items := list.Items
		slices.SortFunc(items, func(a, b unstructured.Unstructured) int {
			return cmp.Compare(a.GetNamespace()+"/"+a.GetName(), b.GetNamespace()+"/"+b.GetName())
		})
		for i := range items {
			item := &items[i]
			item.SetManagedFields(nil)
			item.SetResourceVersion("")
			fmt.Fprintf(&sb, "%s|%s/%s=%v;", gvr, item.GetNamespace(), item.GetName(), item.Object)
		}
	}
	return sb.String()
}

// writeState is a point-in-time write-detection snapshot, pairing the
// cheap action-count signal (create/update/patch/delete/deletecollection
// through the recording Fake) with a live content digest (which also
// catches server-side apply, invisible to the former -- see
// liveContentDigest). A pass wrote something if either signal moved.
type writeState struct {
	actions int
	digest  string
}

func snapshotWrites(f *idiomtest.Fixture) writeState {
	return writeState{actions: writeActionCount(f), digest: liveContentDigest(f)}
}

// wrote reports whether after (taken later) reflects a write that before
// did not.
func (after writeState) wrote(before writeState) bool {
	return after.actions != before.actions || after.digest != before.digest
}

// queueSnapshot is a point-in-time snapshot of f.Queue()'s accumulated call
// counts. idiomtest's queue counts are cumulative across every Run call
// made on a Fixture, so callers diff two snapshots to get a single pass's
// counts.
type queueSnapshot struct {
	done, requeue, requeueAfter, requeueErr, requeueAPIErr int
}

func snapshotQueue(f *idiomtest.Fixture) queueSnapshot {
	q := f.Queue()
	return queueSnapshot{
		done:          q.DoneCallCount(),
		requeue:       q.RequeueCallCount(),
		requeueAfter:  q.RequeueAfterCallCount(),
		requeueErr:    q.RequeueErrCallCount(),
		requeueAPIErr: q.RequeueAPIErrCallCount(),
	}
}

// sub returns the per-pass delta of s over o (s taken after o).
func (s queueSnapshot) sub(o queueSnapshot) queueSnapshot {
	return queueSnapshot{
		done:          s.done - o.done,
		requeue:       s.requeue - o.requeue,
		requeueAfter:  s.requeueAfter - o.requeueAfter,
		requeueErr:    s.requeueErr - o.requeueErr,
		requeueAPIErr: s.requeueAPIErr - o.requeueAPIErr,
	}
}

func (s queueSnapshot) requeues() int {
	return s.requeue + s.requeueAfter + s.requeueErr + s.requeueAPIErr
}

// runReconcile settles caches (a timeout is just another non-quiescent pass) then runs one pass.
func runReconcile(f *idiomtest.Fixture, p pipeline) {
	f.SettleCaches(p.settleTimeout)
	f.Run(p.steps...)
}

// runPass runs one settled pass of p against f (see runReconcile) and
// reports whether it performed any write action and whether it ended
// quiescent: exactly one Done and no requeue or, with allowRequeueAfter,
// exactly one RequeueAfter and nothing else.
func runPass(f *idiomtest.Fixture, p pipeline, allowRequeueAfter bool) (wrote, quiescent bool) {
	before := snapshotWrites(f)
	queueBefore := snapshotQueue(f)

	runReconcile(f, p)

	delta := snapshotQueue(f).sub(queueBefore)
	wrote = snapshotWrites(f).wrote(before)
	quiescent = delta.done == 1 && delta.requeues() == 0
	if allowRequeueAfter && delta.done == 0 && delta.requeueAfter == 1 && delta.requeues() == 1 {
		quiescent = true
	}
	return wrote, quiescent
}

// convergenceOption configures convergence.
type convergenceOption func(*convergenceOptions)

type convergenceOptions struct {
	allowRequeueAfter bool
}

// allowRequeueAfter accepts a zero-write pass ending in exactly one
// RequeueAfter (and no other queue op) as converged: the steady state of a
// controller that waits on a clock, such as a schedule or a deadline.
// Check applies it when Config.AllowRequeueAfter is set.
func allowRequeueAfter() convergenceOption {
	return func(o *convergenceOptions) { o.allowRequeueAfter = true }
}

// convergence returns the invariant that repeated runs of the pipeline
// under test reach a pass that performs no write actions and terminates
// via exactly one Done call (see allowRequeueAfter), within maxPasses
// passes. maxPasses <= 0 uses the same default Check applies (5).
func convergence(maxPasses int, opts ...convergenceOption) Invariant {
	if maxPasses <= 0 {
		maxPasses = defaultMaxReconcilesToConverge
	}
	var o convergenceOptions
	for _, opt := range opts {
		opt(&o)
	}
	return Invariant{
		Name: "Convergence",
		Check: func(f *idiomtest.Fixture) error {
			p, err := pipelineFor(f)
			if err != nil {
				return err
			}

			for range maxPasses {
				wrote, done := runPass(f, p, o.allowRequeueAfter)
				if !wrote && done {
					return nil
				}
			}
			return fmt.Errorf("pipeline did not reach a zero-write Done pass within %d reconciles", maxPasses)
		},
	}
}

// idempotency returns the invariant that one more reconcile pass beyond
// convergence performs zero write actions against the fake client. It
// assumes the pipeline has already converged -- Check orders it right after
// convergence for exactly that reason.
func idempotency() Invariant {
	return Invariant{
		Name: "Idempotency",
		Check: func(f *idiomtest.Fixture) error {
			p, err := pipelineFor(f)
			if err != nil {
				return err
			}

			before := snapshotWrites(f)
			runReconcile(f, p)
			if snapshotWrites(f).wrote(before) {
				return fmt.Errorf("one more reconcile performed a write action after convergence")
			}
			return nil
		},
	}
}

// cacheEntry pairs a cached object's identity (the pointer the store held
// when the snapshot was taken) with a deep copy of its content at that
// moment.
type cacheEntry struct {
	identity runtime.Object
	content  runtime.Object
}

// cacheObjectKey returns the namespace/name key used to match a cached
// object across two snapshots, and whether o carries one (it always does
// for any real Kube object; the check exists only to skip gracefully if
// not).
func cacheObjectKey(o runtime.Object) (string, bool) {
	mo, ok := o.(metav1.Object)
	if !ok {
		return "", false
	}
	return mo.GetNamespace() + "/" + mo.GetName(), true
}

// snapshotCaches deep-copies the current contents of every cache f has
// built, keyed by namespace/name within each cache.
func snapshotCaches(f *idiomtest.Fixture) []map[string]cacheEntry {
	handles := f.Caches()
	out := make([]map[string]cacheEntry, len(handles))
	for i, h := range handles {
		entries := make(map[string]cacheEntry)
		for _, o := range h.List() {
			key, ok := cacheObjectKey(o)
			if !ok {
				continue
			}
			entries[key] = cacheEntry{identity: o, content: o.DeepCopyObject()}
		}
		out[i] = entries
	}
	return out
}

// checkCachesUnmutated compares f's current cache contents against before,
// a snapshot taken earlier by snapshotCaches. An object the store still
// holds under the identical pointer it held at snapshot time (the informer
// never replaced it) must be byte-identical to its snapshotted content --
// otherwise something mutated it in place. An object the informer replaced
// with a new pointer is not compared: that reflects a legitimate cache
// update (e.g. observing this very reconcile's own write), not a mutation
// of the shared object.
func checkCachesUnmutated(f *idiomtest.Fixture, before []map[string]cacheEntry) error {
	handles := f.Caches()
	for i, h := range handles {
		if i >= len(before) {
			continue
		}
		for _, o := range h.List() {
			key, ok := cacheObjectKey(o)
			if !ok {
				continue
			}
			entry, ok := before[i][key]
			if !ok {
				continue
			}
			if entry.identity != o {
				continue
			}
			if !reflect.DeepEqual(entry.content, o) {
				return fmt.Errorf("cached object %s was mutated in place during a reconcile", key)
			}
		}
	}
	return nil
}

// cacheImmutability returns the invariant that a reconcile pass never
// mutates an object in a fixture's caches in place -- every cached object a
// step reads must be deep-copied before it's written to, matching
// Cache.List and Cache.Get's sharing contract.
func cacheImmutability() Invariant {
	return Invariant{
		Name: "CacheImmutability",
		Check: func(f *idiomtest.Fixture) error {
			p, err := pipelineFor(f)
			if err != nil {
				return err
			}

			before := snapshotCaches(f)
			runReconcile(f, p)
			return checkCachesUnmutated(f, before)
		},
	}
}
