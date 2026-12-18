package pause

import (
	"context"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// ObjectContext reads and writes this step's object in the context. It is
// satisfied by ctxkey.Key; adapt typedctx keys with typedctx.AsCtxKey.
type ObjectContext[V any] interface {
	MustValue(context.Context) V
	Set(context.Context, V) context.Context
}

// CopyableStatusObject extends HasStatusConditions with runtime.Object so
// Pause and SelfPause can deep-copy an object before mutating it. It is
// local to these two step functions; Handler and SelfPauseHandler keep
// using HasStatusConditions unchanged.
type CopyableStatusObject interface {
	HasStatusConditions
	runtime.Object
}

// Pause is a guard step that pauses and unpauses reconciliation via the
// Paused status condition. Handler offers the same behavior for handler
// chains.
//
// If the pause label is present, it ensures the Paused condition (patching
// status if needed) and terminates the pipeline with Done. If the label is
// absent it removes a stale Paused condition (if any) and continues.
//
//	var widgetKey = ctxkey.New[*Widget]()
//
//	state.Sequence(
//	    pause.Pause("example.com/paused", widgetKey, patchStatus),
//	    // ... rest of the pipeline runs only when unpaused
//	)
//
// Queue operations are resolved via queue.NewQueueOperationsCtx.
//
// Pause mutates a deep copy of the object read from context, never the
// object itself, since that object may be shared with an informer cache.
// When paused, the pipeline terminates and the API server and informer
// deliver the updated object on a later reconcile. When unpausing removes a
// stale Paused condition, the rest of the pipeline continues with the exact
// object passed to patchStatus (including any in-place changes patchStatus
// made to it), stored back into the context via object.
func Pause[K CopyableStatusObject](
	pausedLabelKey string,
	object ObjectContext[K],
	patchStatus func(context.Context, K) error,
) state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		ops := queue.NewQueueOperationsCtx()
		obj := object.MustValue(ctx)
		if IsPaused(obj, pausedLabelKey) {
			if obj.FindStatusCondition(ConditionTypePaused) != nil {
				ops.Done(ctx)
				return nil
			}
			// DeepCopyObject returns the same concrete type K for every
			// generated Kubernetes type, so this assertion is safe.
			cp := obj.DeepCopyObject().(K)
			cp.SetStatusCondition(NewPausedCondition(pausedLabelKey))
			cp.SetManagedFields(nil)
			if err := patchStatus(ctx, cp); err != nil {
				ops.RequeueAPIErr(ctx, err)
				return nil
			}
			ops.Done(ctx)
			return nil
		}

		if obj.FindStatusCondition(ConditionTypePaused) == nil {
			return state.Continue(ctx, next)
		}

		cp := obj.DeepCopyObject().(K)
		cp.RemoveStatusCondition(ConditionTypePaused)
		cp.SetManagedFields(nil)
		if err := patchStatus(ctx, cp); err != nil {
			ops.RequeueAPIErr(ctx, err)
			return nil
		}
		return state.Continue(object.Set(ctx, cp), next)
	})
}

// SelfPause is a terminal step for when the controller pauses itself
// because it cannot make progress without human intervention. It sets the
// self-paused condition, adds the pause label attributed to ownerUID, and
// terminates with Done. Use sparingly; prefer backoff/retry.
// SelfPauseHandler offers the same behavior for handler chains.
//
// SelfPause mutates a deep copy of the object read from context, never the
// object itself, since that object may be shared with an informer cache.
// The rest of the pipeline continues to observe the original object view;
// the API server and informer deliver the updated object on a later
// reconcile.
func SelfPause[K CopyableStatusObject](
	pausedLabelKey string,
	ownerUID types.UID,
	object typedctx.MustValueContext[K],
	patch, patchStatus func(context.Context, K) error,
) state.NewStep {
	return state.NewTerminalStepFunc(func(ctx context.Context) {
		ops := queue.NewQueueOperationsCtx()
		obj := object.MustValue(ctx)
		// DeepCopyObject returns the same concrete type K for every
		// generated Kubernetes type, so this assertion is safe.
		cp := obj.DeepCopyObject().(K)
		cp.SetStatusCondition(NewSelfPausedCondition(pausedLabelKey))
		if err := patchStatus(ctx, cp); err != nil {
			ops.RequeueErr(ctx, err)
			return
		}
		labels := cp.GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}
		labels[pausedLabelKey] = string(ownerUID)
		cp.SetLabels(labels)
		if err := patch(ctx, cp); err != nil {
			utilruntime.HandleError(err)
			ops.RequeueAPIErr(ctx, err)
			return
		}
		ops.Done(ctx)
	})
}
