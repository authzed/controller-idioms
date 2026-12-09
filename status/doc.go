// Package status writes an object's status once per reconcile pass, however
// many steps had something to say about it and however the pass ended.
//
// The Example shows the idea: two steps each record a condition with a
// Handle made by Of, and the Handle's Batched writes both in one call, at
// the end of the pass, before it passes queue.Done on to the queue.
//
// # The problem
//
// A reconcile pass is often built from several steps that each have an
// opinion about a status condition — one step notices a dependency is
// missing and wants to set a "Degraded" condition, another clears it once
// the dependency reappears, a third records "Reconciling" while work is in
// flight. Patching status once per step is wasteful (multiple API calls for
// one reconcile) and, worse, can race: a later step's patch can silently
// clobber an earlier step's condition if both compute their patch from a
// stale copy of the object.
//
// # Batched
//
// Batched wraps a group of state.NewStep values so that, instead of calling
// patchStatus themselves, the steps call Set and Remove to record what they
// want the final condition state to look like. Batched applies every
// recorded mutation in the order it was made — so a later Set of the same
// condition type wins, exactly as repeated calls to
// k8s.io/apimachinery/pkg/api/meta.SetStatusCondition would — and issues at
// most one patchStatus call once the wrapped steps finish:
//
//	var ctxObject = ctxkey.New[*MyObject]()
//
//	pipeline := status.Batched(ctxObject, patchStatus,
//	    state.Do(func(ctx context.Context) context.Context {
//	        if !dependencyReady(ctx) {
//	            status.Set(ctx, metav1.Condition{
//	                Type:    "Degraded",
//	                Status:  metav1.ConditionTrue,
//	                Reason:  "DependencyMissing",
//	                Message: "waiting for dependency",
//	            })
//	            return ctx
//	        }
//	        status.Remove(ctx, "Degraded")
//	        return ctx
//	    }),
//	    state.Do(func(ctx context.Context) context.Context {
//	        status.Set(ctx, metav1.Condition{
//	            Type:   "Reconciling",
//	            Status: metav1.ConditionTrue,
//	            Reason: "InProgress",
//	        })
//	        return ctx
//	    }),
//	)
//
//	state.Run(ctx, state.Sequence(pipeline, queue.Done))
//
// Update records a mutation of any status field, not only conditions, and
// is applied in call order with Set and Remove. Pending returns a copy of
// the object with the mutations recorded so far, for a step that must
// compute from the would-be status; the object in context stays the
// pre-flush one.
//
// If none of the wrapped steps record a mutation, or the mutated copy is
// semantically equal to the object, Batched never calls patchStatus —
// there's nothing to write.
//
// # Handle
//
// Of fixes the object type once, at package level, and returns a Handle
// whose Batched, Flush, Set, Remove, Update, Pending and Wrote need no
// object key and no type argument: Update takes a func(K) the compiler
// checks, where the package-level Update is checked against the Batched
// object only when the status is written. A Handle also reaches its own
// extent from inside another object's.
//
// # Flush timing and the queue
//
// The flush happens once, after every wrapped step has run, regardless of
// whether the pipeline went on to continue or terminated (for example via
// queue.Requeue or queue.Done) inside the wrapped steps — mutations
// accumulated before a requeue are not lost. The one case that does not
// flush is a panic: if a wrapped step panics, Batched lets the panic
// propagate untouched and does not patch, since the accumulated mutations
// reflect work that never finished.
//
// Batched is meant to be the single status writer for a reconcile pass, so
// it holds back the pass's terminal queue operation until the status write
// has happened: inside its extent, queue operations made through the default
// queue.NewQueueOperationsCtx key are recorded rather than performed. After
// the flush, the held operation is replayed on the real queue; if
// patchStatus failed, the real queue is requeued with the patch error
// instead: RequeueAPIErr for an error that carries a Kubernetes API status,
// RequeueErr for any other. The real queue sees exactly one operation per
// pass. If the wrapped steps continue the pipeline without a queue
// operation, a patchStatus error is only reported with
// utilruntime.HandleError.
//
// Flush writes the mutations recorded so far mid-extent, for a step that
// must not run before the status is written. The end flush writes only if
// something was recorded after the Flush, and then writes the whole status
// again: what the Flush wrote plus what was recorded since.
//
// Because the flush runs when the wrapped pipeline's extent ends, wrapping
// steps that remove the object's finalizer (a finalize/teardown recipe, for
// example) means the flush patches an object that may already be
// undergoing deletion — the patch can fail with NotFound or Conflict. That
// failure goes to RequeueAPIErr (which never marks the key done: it requeues
// rate-limited, so the pass retries against the finished deletion)
// or, on a continuing extent, to utilruntime.HandleError, so this is
// best-effort by design, not a bug. Callers on a deletion path should either
// keep finalizer removal outside the Batched extent, or accept best-effort
// status reporting once the finalizer is gone.
//
// # resourceVersion preconditions
//
// The first status write of an extent carries the resourceVersion of the
// object the pass started with, so a patchStatus that sends it (an
// UpdateStatus, say) fails with a Conflict if the object changed since it
// was read. A later write, after a Flush, sends none: the Flush moved the
// live resourceVersion, and the pass knows only that it did.
//
// A step that writes the object itself, to apply a label for example,
// moves the resourceVersion too, and the status write would then conflict
// with the pass's own write. Such a step calls Wrote with the
// resourceVersion its write returned, and the next status write sends that
// one instead. ExampleWrote shows it. When extents are nested, use the
// Handle's Wrote, so the resourceVersion reaches the extent of the object
// that was written.
//
// # Outside a Batched extent
//
// Set, Remove, Update, and Pending read an accumulator that only exists
// inside a Batched extent. Calling any of them outside one — a step wired
// into a pipeline that forgot to wrap it in Batched, say — reports a
// descriptive error via utilruntime.HandleError and otherwise does nothing. This is deliberately
// louder than a silent drop (which would hide the wiring bug) but not a
// panic (a status-reporting helper misfiring should not crash the
// controller).
package status
