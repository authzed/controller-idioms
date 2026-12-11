package finalizer

import (
	"context"

	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// ApplyRemoveFunc removes a finalizer from obj. Finalizer.Remove is one.
// Finalize relies on two things: it must do nothing when obj does not have
// the finalizer, and a returned error requeues the pass.
type ApplyRemoveFunc[K component.KubeObject] func(ctx context.Context, obj K) (K, error)

// Finalize is the state-pipeline recipe for a finalizer-gated teardown: an
// object that is not being deleted passes through untouched, but once it
// carries a deletion timestamp, Finalize runs teardown -- in order, as a
// state.Sequence -- and only removes the finalizer once every teardown step
// has run to completion.
//
//	cleanup := finalizer.New[*v1.MyObject](client, gvr, gvk, "example.com/cleanup")
//	state.Sequence(
//	    finalizer.Finalize(ctxObject, cleanup.Remove,
//	        managed.Teardown(), // one or more teardown steps
//	    ),
//	    // downstream steps only run when the object is not being deleted
//	)
//
// object.GetDeletionTimestamp() == nil: Finalize continues the pipeline
// immediately -- none of teardown runs, and remove is never called.
//
// object.GetDeletionTimestamp() != nil: teardown runs as a state.Sequence.
// A terminal step inside teardown (for example component.Managed.Teardown,
// which requeues once it has issued deletes, or a step that requeues
// because a lookup failed) terminates Finalize outright: next is never
// reached, and neither is remove -- the next reconcile picks teardown back
// up from wherever it left off. Only once every teardown step has continued
// does Finalize call remove(ctx, object):
//
//   - remove error: requeues via queue.NewQueueOperationsCtx().RequeueAPIErr
//     and terminates.
//   - remove success: queues Done via queue.NewQueueOperationsCtx().Done
//     and terminates.
//
// Either way, Finalize's own next is unreachable once the object is being
// deleted -- the deleting branch always ends in a terminal, never in next.
//
// Finalize does not check whether the finalizer is present before calling
// remove: Finalizer.Remove already does nothing when it is absent.
func Finalize[K component.KubeObject](object typedctx.MustValueContext[K], remove ApplyRemoveFunc[K], teardown ...state.NewStep) state.NewStep {
	removeStep := state.NewStepFunc(func(ctx context.Context, _ state.Step) state.Step {
		if _, err := remove(ctx, object.MustValue(ctx)); err != nil {
			queue.NewQueueOperationsCtx().RequeueAPIErr(ctx, err)
			return nil
		}
		queue.NewQueueOperationsCtx().Done(ctx)
		return nil
	})
	// deleting's own next is deliberately nil: a terminal reached anywhere
	// inside teardown or removeStep must stop here, never falling through to
	// Finalize's next.
	deleting := state.Sequence(append(append([]state.NewStep{}, teardown...), removeStep)...)

	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		obj := object.MustValue(ctx)
		if obj.GetDeletionTimestamp() == nil {
			return state.Continue(ctx, next)
		}
		return deleting(nil).Run(ctx)
	})
}
