package finalizer

import (
	"context"

	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
)

// ObjectContext reads and writes the finalizable object in the context.
// ctxkey.Key satisfies it natively; adapt typedctx keys with typedctx.AsCtxKey.
type ObjectContext[K any] interface {
	MustValue(context.Context) K
	Set(context.Context, K) context.Context
}

// SetFinalizer is a guard step that calls add on the object unless it is
// being deleted, then threads the refreshed object into context for the
// rest of the pipeline. SetFinalizerHandler offers the same behavior for
// handler chains.
//
//	cleanup := finalizer.New[*v1.MyObject](client, gvr, gvk, "example.com/cleanup")
//	state.Sequence(
//	    finalizer.SetFinalizer(ctxObject, cleanup.Add),
//	    // downstream steps see the object with the finalizer applied
//	)
//
// add runs on every pass of a live object, so it must do nothing, and make
// no API call, when the object already has the finalizer. Finalizer.Add
// does.
//
// On an API error from add, it requeues via
// queue.NewQueueOperationsCtx().RequeueAPIErr and terminates the pipeline.
// The step resolves queue operations via the process-global
// queue.NewQueueOperationsCtx rather than through an injectable field.
func SetFinalizer[K component.KubeObject](object ObjectContext[K], add ApplyAddFunc[K]) state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		obj := object.MustValue(ctx)
		if obj.GetDeletionTimestamp() == nil {
			refreshed, err := add(ctx, obj)
			if err != nil {
				queue.NewQueueOperationsCtx().RequeueAPIErr(ctx, err)
				return nil
			}
			ctx = object.Set(ctx, refreshed)
		}
		return state.Continue(ctx, next)
	})
}
