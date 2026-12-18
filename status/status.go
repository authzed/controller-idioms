package status

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// HasStatusConditions is an interface that any object implementing standard
// condition accessors will satisfy.
//
// This is the same shape as pause.HasStatusConditions; it is declared again
// here (rather than imported) so that status has no dependency on pause —
// reusing pause's interface would couple the two packages for no reason
// other than avoiding a few lines of duplication (see the Annotator
// precedent in adopt and component, each of which declares its own
// copy of a small structural interface rather than import one another).
type HasStatusConditions interface {
	metav1.Object
	runtime.Object
	FindStatusCondition(conditionType string) *metav1.Condition
	SetStatusCondition(metav1.Condition)
	RemoveStatusCondition(conditionType string)
	GetStatusConditions() *[]metav1.Condition
}

// Object is the constraint on Batched, Flush and Pending. Update works on any
// Object; Set and Remove also need HasStatusConditions.
type Object interface {
	metav1.Object
	runtime.Object
}

// mutation is one recorded Set, Remove, or Update call.
type mutation func(Object)

// box accumulates an extent's mutations; locked because Parallel branches share it.
type box struct {
	mu        sync.Mutex
	mutations []mutation
	// written are mutations a Flush already patched; later writes build on them.
	written []mutation
	// rv, when rvSet, is the resourceVersion a step's own write produced
	// (see Wrote); the next status write uses it as its precondition.
	rv    string
	rvSet bool
}

func (b *box) append(m mutation) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mutations = append(b.mutations, m)
}

func (b *box) wrote(rv string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rv, b.rvSet = rv, true
}

// resourceVersion returns the resourceVersion recorded by Wrote, if any.
func (b *box) resourceVersion() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rv, b.rvSet
}

// usedResourceVersion forgets rv once a status write has moved the live
// resourceVersion past it, unless a later Wrote replaced it meanwhile.
func (b *box) usedResourceVersion(rv string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rvSet && b.rv == rv {
		b.rv, b.rvSet = "", false
	}
}

func (b *box) snapshot() []mutation {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append(append([]mutation(nil), b.written...), b.mutations...)
}

// drain returns the written and the pending mutations and clears the pending ones.
func (b *box) drain() (written, pending []mutation) {
	b.mu.Lock()
	defer b.mu.Unlock()
	pending = b.mutations
	b.mutations = nil
	return append([]mutation(nil), b.written...), pending
}

func (b *box) markWritten(m []mutation) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.written = append(b.written, m...)
}

var boxKey = ctxkey.New[*box]()

var queueOps = queue.NewQueueOperationsCtx()

// heldOp is a queue operation to replay on the real queue after the flush.
type heldOp struct {
	detail string
	cause  error
	replay func(queue.Interface)
}

// holdingQueue holds the first op and, like the real queue, cancels the extent's context.
type holdingQueue struct {
	real   queue.Interface
	cancel context.CancelFunc

	mu sync.Mutex
	op *heldOp
}

func (q *holdingQueue) hold(op heldOp) {
	q.mu.Lock()
	if q.op == nil {
		q.op = &op
	}
	q.mu.Unlock()
	q.cancel()
}

func (q *holdingQueue) take() *heldOp {
	q.mu.Lock()
	defer q.mu.Unlock()
	op := q.op
	q.op = nil
	return op
}

func (q *holdingQueue) Done() {
	q.hold(heldOp{detail: "done", replay: queue.Interface.Done})
}

func (q *holdingQueue) RequeueAfter(d time.Duration) {
	q.hold(heldOp{detail: "requeued", replay: func(r queue.Interface) { r.RequeueAfter(d) }})
}

func (q *holdingQueue) Requeue() {
	q.hold(heldOp{detail: "requeued", replay: queue.Interface.Requeue})
}

func (q *holdingQueue) RequeueErr(err error) {
	q.hold(heldOp{detail: "requeued", cause: err, replay: func(r queue.Interface) { r.RequeueErr(err) }})
}

func (q *holdingQueue) RequeueAPIErr(err error) {
	q.hold(heldOp{detail: "requeued", cause: err, replay: func(r queue.Interface) { r.RequeueAPIErr(err) }})
}

func (q *holdingQueue) Error() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.op != nil && q.op.cause != nil {
		return q.op.cause
	}
	return q.real.Error()
}

// resolveObject reads object's value from ctx without panicking, so a
// missing object key cannot crash flush from inside an AfterOutcome hook.
// When object also implements a non-panicking Value(context.Context) (K,
// bool) accessor (true of ctxkey.Key and typedctx.Key), that is used
// directly; otherwise object.MustValue is called under recover, and a panic
// is reported as a missing value.
func resolveObject[K any](ctx context.Context, object typedctx.MustValueContext[K]) (obj K, ok bool) {
	if vc, isVC := object.(interface {
		Value(context.Context) (K, bool)
	}); isVC {
		return vc.Value(ctx)
	}

	defer func() {
		if recover() != nil {
			var zero K
			obj, ok = zero, false
		}
	}()
	obj = object.MustValue(ctx)
	ok = true
	return obj, ok
}

// applyTo mutates a deep copy, never obj, which may be shared with a cache.
func applyTo[K Object](obj K, mutations []mutation) K {
	// DeepCopyObject returns the same concrete type K for every generated
	// Kubernetes type, so this assertion is safe.
	cp := obj.DeepCopyObject().(K)
	for _, m := range mutations {
		m(cp)
	}
	return cp
}

func record(ctx context.Context, m mutation, what string) {
	recordIn(ctx, boxKey, m, what)
}

// recordIn appends m to the box under key: boxKey for the nearest Batched
// extent, or a Handle's own key for that Handle's extent.
func recordIn(ctx context.Context, key *ctxkey.Key[*box], m mutation, what string) {
	if b, ok := boxIn(ctx, key, what); ok {
		b.append(m)
	}
}

// boxIn returns the box under key, reporting via utilruntime.HandleError
// when there is none.
func boxIn(ctx context.Context, key *ctxkey.Key[*box], what string) (*box, bool) {
	b, ok := key.Value(ctx)
	if !ok || b == nil {
		utilruntime.HandleError(fmt.Errorf(
			"%s called outside a status.Batched extent; dropped", what))
		return nil, false
	}
	return b, true
}

// Wrote records that a step wrote the enclosing Batched extent's object
// itself (for example, to apply a label) and that the write returned
// resourceVersion. The extent's next status write sends resourceVersion as
// its precondition instead of the entry object's: the step's write made that
// one stale, so sending it would make the status write conflict. Call Wrote
// after each such write; the latest call wins. A status write uses it once:
// that write moves the live resourceVersion again, so later writes send
// none, as after a Flush. Wrote(ctx, "") makes the next status write send
// no resourceVersion, so it is not conditional.
//
// Wrote records into the innermost Batched extent. When extents are nested,
// a step that wrote an outer extent's object must call that object's
// Handle.Wrote instead: recorded in the inner extent, the resourceVersion of
// another object would make the inner status write conflict on every pass.
// See Set for out-of-extent behavior.
func Wrote(ctx context.Context, resourceVersion string) {
	wroteIn(ctx, boxKey, resourceVersion, "status.Wrote")
}

func wroteIn(ctx context.Context, key *ctxkey.Key[*box], resourceVersion, what string) {
	if b, ok := boxIn(ctx, key, what); ok {
		b.wrote(resourceVersion)
	}
}

// Set records that conditionType should be set to cond when the enclosing
// Batched extent flushes. Later calls to Set for the same condition type win
// over earlier ones, applied in call order (the same semantics as calling
// meta.SetStatusCondition repeatedly).
//
// Set is a no-op outside a Batched extent: rather than panic (too harsh for
// a status-reporting helper) or drop the condition silently (which would
// hide a real wiring bug), it reports the problem via
// utilruntime.HandleError and returns. The same applies at flush when the
// Batched object does not implement HasStatusConditions.
func Set(ctx context.Context, cond metav1.Condition) {
	what := fmt.Sprintf("status.Set(%q)", cond.Type)
	record(ctx, withConditions(what, func(o HasStatusConditions) { o.SetStatusCondition(cond) }), what)
}

// Remove records that conditionType should be removed when the enclosing
// Batched extent flushes. See Set for ordering and out-of-extent behavior.
func Remove(ctx context.Context, conditionType string) {
	what := fmt.Sprintf("status.Remove(%q)", conditionType)
	record(ctx, withConditions(what, func(o HasStatusConditions) { o.RemoveStatusCondition(conditionType) }), what)
}

func withConditions(what string, m func(HasStatusConditions)) mutation {
	return func(o Object) {
		c, ok := o.(HasStatusConditions)
		if !ok {
			utilruntime.HandleError(fmt.Errorf(
				"%s: %T has no status conditions; mutation dropped", what, o))
			return
		}
		m(c)
	}
}

// Update records an arbitrary mutation of the object (any status field, not
// only conditions), applied at flush in call order with Set and Remove. K
// must be the enclosing Batched's object type; a mismatch is reported via
// utilruntime.HandleError at flush and the mutation is skipped. See Set for
// out-of-extent behavior.
func Update[K any](ctx context.Context, mutate func(K)) {
	record(ctx, func(o Object) {
		k, ok := o.(K)
		if !ok {
			utilruntime.HandleError(fmt.Errorf(
				"status.Update: object is %T, not %T; mutation dropped", o, k))
			return
		}
		mutate(k)
	}, "status.Update")
}

// Pending returns a deep copy of object with every mutation recorded so far
// in the enclosing Batched extent applied, for steps that compute from the
// would-be status rather than the pre-flush object. It does not consume the
// recorded mutations. Outside a Batched extent it reports via
// utilruntime.HandleError and returns an unmodified copy. Like
// object.MustValue, it panics if the object is not in context.
func Pending[K Object](ctx context.Context, object typedctx.MustValueContext[K]) K {
	return pendingIn(ctx, boxKey, object, "status.Pending")
}

func pendingIn[K Object](ctx context.Context, key *ctxkey.Key[*box], object typedctx.MustValueContext[K], what string) K {
	obj := object.MustValue(ctx)
	b, ok := key.Value(ctx)
	if !ok || b == nil {
		utilruntime.HandleError(fmt.Errorf("%s called outside a status.Batched extent", what))
		return applyTo[K](obj, nil)
	}
	return applyTo(obj, b.snapshot())
}

// write patches the mutations recorded since the last write, applied on top
// of the ones already written, and marks them written. A patch error drops
// them.
func write[K Object](ctx context.Context, b *box, object typedctx.MustValueContext[K], patchStatus func(context.Context, K) error) error {
	written, pending := b.drain()
	if len(pending) == 0 {
		return nil
	}
	obj, ok := resolveObject(ctx, object)
	if !ok {
		utilruntime.HandleError(fmt.Errorf(
			"status: Batched flush: object not found in context; %d mutation(s) dropped", len(pending)))
		return nil
	}
	base := applyTo(obj, written)
	cp := applyTo(base, pending)
	if equality.Semantic.DeepEqual(base, cp) {
		b.markWritten(pending)
		return nil
	}
	cp.SetManagedFields(nil)
	rv, rvSet := b.resourceVersion()
	switch {
	case rvSet:
		// A step's own write produced rv; it is the live resourceVersion.
		cp.SetResourceVersion(rv)
	case len(written) > 0:
		// An earlier write moved the live resourceVersion past the entry object's.
		cp.SetResourceVersion("")
	}
	if err := patchStatus(ctx, cp); err != nil {
		return err
	}
	if rvSet {
		b.usedResourceVersion(rv)
	}
	b.markWritten(pending)
	return nil
}

// apiStatusError is an error carrying a Kubernetes API status. errors.AsType
// needs an error type, which apierrors.APIStatus alone is not.
type apiStatusError interface {
	error
	apierrors.APIStatus
}

// requeueErr routes err through RequeueAPIErr when it carries a Kubernetes
// API status and through RequeueErr otherwise.
func requeueErr(ctx context.Context, err error) {
	if _, ok := errors.AsType[apiStatusError](err); ok {
		queueOps.RequeueAPIErr(ctx, err)
		return
	}
	queueOps.RequeueErr(ctx, err)
}

// Flush writes the mutations recorded so far in the enclosing Batched extent
// now, with the same rules as the flush at the end of the extent, and
// continues. Later mutations are written at the end on top of the flushed
// ones, with the resourceVersion cleared because the Flush advanced it;
// Pending keeps seeing both. Use it when a step must not run before
// the status is written (for example, a self-pause label that would hide an
// unwritten failure condition). A patch error ends the pass: an error that
// carries a Kubernetes API status goes to RequeueAPIErr, any other to
// RequeueErr; with no queue in context the error is reported via
// utilruntime.HandleError and the step ends. Outside a Batched extent Flush
// reports via utilruntime.HandleError and continues.
func Flush[K Object](
	object typedctx.MustValueContext[K],
	patchStatus func(context.Context, K) error,
) state.NewStep {
	// The closure is written here, not in flushIn, so the state is named Flush.
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		return flushIn(ctx, next, boxKey, object, patchStatus, "status.Flush")
	})
}

func flushIn[K Object](
	ctx context.Context,
	next state.Step,
	key *ctxkey.Key[*box],
	object typedctx.MustValueContext[K],
	patchStatus func(context.Context, K) error,
	what string,
) state.Step {
	b, ok := key.Value(ctx)
	if !ok || b == nil {
		utilruntime.HandleError(fmt.Errorf("%s called outside a status.Batched extent", what))
		return state.Continue(ctx, next)
	}
	if err := write(ctx, b, object, patchStatus); err != nil {
		if q, ok := queueOps.Value(ctx); !ok || q == nil {
			utilruntime.HandleError(err)
			return nil
		}
		requeueErr(ctx, err)
		return nil
	}
	return state.Continue(ctx, next)
}

// Batched runs steps under an accumulator that collects every Set, Remove,
// and Update call made during their extent, and flushes them as at most one
// patchStatus call once the extent ends. It is meant to be the single status
// writer for a reconcile pass, wrapping a pipeline that ends in a queue
// operation (queue.Done, queue.Requeue, ...).
//
// object resolves the pipeline's object (the same K that patchStatus
// patches) from context: a ctxkey.Key, typedctx.Key or
// typedctx.DefaultingKey all satisfy typedctx.MustValueContext.
// The flush resolves the object from the context Batched's extent ends
// with, which on a terminated extent is the context Batched was entered
// with: values that wrapped steps add before a terminal queue operation are
// not visible to it, so populate the object key before Batched. A missing
// object turns the flush into a logged no-op rather than a patch.
// Steps inside the extent that read the object still see the pre-flush
// object; use Pending to see the recorded mutations applied.
//
// Steps that patch status directly, such as pause's handlers, should run
// outside Batched: composing them inside it causes a second, separate
// patch, and the end flush overwrites their write.
//
// Flush semantics:
//
//   - Zero recorded mutations means zero patches — Batched never calls
//     patchStatus speculatively.
//   - Otherwise, the mutations are applied in call order to a deep copy of
//     the object. If the copy is semantically equal to the original
//     (equality.Semantic.DeepEqual) there is no patch; otherwise
//     SetManagedFields(nil) is applied to the copy (mirroring pause's patch
//     preparation) and patchStatus is called once with it. The object read
//     from context, which may be shared with an informer cache, is never
//     mutated.
//
// Queue operations: when the context carries a queue under the default
// queue.NewQueueOperationsCtx key, Batched replaces it for its extent with
// one that holds the first queue operation back (and cancels the extent's
// context, as the real queue would) instead of performing it. Once the
// extent ends Batched flushes, then:
//
//   - if an operation was held and the flush succeeded or had nothing to
//     write, it replays that operation on the real queue;
//   - if an operation was held and patchStatus failed, it requeues with the
//     patch error on the real queue instead (RequeueAPIErr for an error that
//     carries a Kubernetes API status, RequeueErr otherwise), and the held
//     operation is dropped. RequeueAPIErr never marks the key Done, so a
//     failed write, whatever the held operation was (even Done), leaves the
//     key queued: after the server's suggested delay, else rate-limited.
//
// Either way the real queue sees exactly one operation, after the status
// write, and outcome-aware middleware outside Batched observes the
// operation that was actually performed. If the wrapped steps continue the
// pipeline without a queue operation, a patchStatus error is reported with
// utilruntime.HandleError only and the pipeline continues; the same holds
// when there is no queue in context, and a terminated extent with no queue
// operation likewise only logs a flush error. Only the first queue operation is held,
// even across Parallel branches. A step that makes a queue operation and
// then continues anyway is a misuse: Batched replays the held operation and
// the steps after it run, so the queue may see a second operation from them.
//
// Flush does not run if the wrapped steps panic: the accumulated mutations
// reflect partially-computed state that should not be persisted, any held
// queue operation is dropped, and the panic propagates untouched (Batched
// does not recover it).
func Batched[K Object](
	object typedctx.MustValueContext[K],
	patchStatus func(context.Context, K) error,
	steps ...state.NewStep,
) state.NewStep {
	return batched(object, patchStatus, nil, steps...)
}

// batched is Batched, with the extent's box also bound under own when own
// is not nil (a Handle's extent), so the Handle finds its own box even
// inside another object's extent. boxKey is always bound, so the
// package-level Set, Remove, Update, Pending, Wrote and Flush keep working
// inside a Handle's extent.
func batched[K Object](
	object typedctx.MustValueContext[K],
	patchStatus func(context.Context, K) error,
	own *ctxkey.Key[*box],
	steps ...state.NewStep,
) state.NewStep {
	flush := func(ctx context.Context, b *box) error {
		return write(ctx, b, object, patchStatus)
	}

	inner := state.Sequence(steps...)
	return func(next state.Step) state.Step {
		return state.StepFunc(func(entry context.Context) state.Step {
			b := &box{}
			var held *holdingQueue
			mw := state.Compose(
				state.Before(func(ctx context.Context) context.Context {
					ctx = boxKey.Set(ctx, b)
					if own != nil {
						ctx = own.Set(ctx, b)
					}
					q, ok := queueOps.Value(ctx)
					if !ok || q == nil {
						return ctx
					}
					ctx, cancel := context.WithCancel(ctx)
					held = &holdingQueue{real: q, cancel: cancel}
					return queueOps.WithValue(ctx, held)
				}),
				// AfterOutcome, not Deferred: only it can see OutcomePanicked without recovering.
				state.AfterOutcome(func(ctx context.Context, outcome state.Outcome) context.Context {
					if outcome.Kind == state.OutcomePanicked {
						if held != nil {
							held.cancel()
						}
						return ctx
					}
					var op *heldOp
					if held != nil {
						op = held.take()
					}
					// A held op cancelled the extent's context; write under the entry context.
					flushCtx := ctx
					if op != nil {
						flushCtx = entry
					}
					err := flush(flushCtx, b)
					switch {
					case op != nil && err != nil:
						requeueErr(entry, err)
					case op != nil:
						state.RecordTermination(entry, op.detail, op.cause)
						op.replay(held.real)
					case err != nil:
						utilruntime.HandleError(err)
					}
					if outcome.Kind != state.OutcomeContinued {
						if held != nil {
							held.cancel()
						}
						return ctx
					}
					ctx = boxKey.Set(ctx, nil)
					if own != nil {
						// Restore the Handle's enclosing extent, if any, rather
						// than hide it.
						outer, _ := own.Value(entry)
						ctx = own.Set(ctx, outer)
					}
					if held != nil {
						ctx = queueOps.WithValue(ctx, held.real)
					}
					return ctx
				}),
			)
			return mw.Wrap(inner)(next).Run(entry)
		})
	}
}
