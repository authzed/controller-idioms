package status

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

func TestHandleBatchesLikeBatched(t *testing.T) {
	ctx, ctxObject, _, patchStatus, events, patched := queueFixture(t, newMyObject(), nil)
	h := Of(ctxObject)

	var flushed, pending *MyObject
	state.Run(ctx, h.Batched(patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			h.Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ok"})
			return ctx
		}),
		h.Flush(patchStatus),
		state.Do(func(ctx context.Context) context.Context {
			flushed = *patched
			h.Remove(ctx, "Ready")
			h.Update(ctx, func(o *MyObject) { o.Status.ObservedGeneration = 3 })
			// The package-level functions reach a Handle's extent too.
			Set(ctx, metav1.Condition{Type: "Degraded", Status: metav1.ConditionTrue, Reason: "Late"})
			pending = h.Pending(ctx)
			return ctx
		}),
		queue.Done,
	))

	require.Equal(t, []string{"patch", "patch", "done"}, *events)
	require.NotNil(t, flushed.FindStatusCondition("Ready"))
	require.Equal(t, int64(3), pending.Status.ObservedGeneration)
	require.Nil(t, (*patched).FindStatusCondition("Ready"))
	require.NotNil(t, (*patched).FindStatusCondition("Degraded"))
	require.Equal(t, int64(3), (*patched).Status.ObservedGeneration)
}

// A Handle reaches its own extent from inside another object's, where the
// package-level Update would land in the inner extent and be dropped.
func TestHandleFindsItsOwnExtentWhenNested(t *testing.T) {
	getErrors := captureErrors(t)
	ctx, ctxObject, _, patchStatus, events, patched := queueFixture(t, newMyObject(), nil)
	h := Of(ctxObject)

	ctxCronJob := typedctx.WithDefault[*batchv1.CronJob](nil)
	ctx = ctxCronJob.WithValue(ctx, &batchv1.CronJob{})
	var cronJobPatches int
	patchCronJob := func(context.Context, *batchv1.CronJob) error { cronJobPatches++; return nil }

	state.Run(ctx, h.Batched(patchStatus,
		Batched(ctxCronJob, patchCronJob,
			state.Do(func(ctx context.Context) context.Context {
				h.Update(ctx, func(o *MyObject) { o.Status.ObservedGeneration = 5 })
				Update(ctx, func(o *MyObject) { o.Status.ObservedGeneration = 9 })
				return ctx
			}),
		),
		state.Do(func(ctx context.Context) context.Context {
			require.Equal(t, int64(5), h.Pending(ctx).Status.ObservedGeneration,
				"the Handle's extent is visible again after the inner one")
			return ctx
		}),
		queue.Done,
	))

	require.Equal(t, []string{"patch", "done"}, *events)
	require.Equal(t, int64(5), (*patched).Status.ObservedGeneration)
	require.Equal(t, 0, cronJobPatches, "the mistyped package-level Update is dropped")
	errs := getErrors()
	require.Len(t, errs, 1)
	require.Contains(t, errs[0].Error(), "status.Update: object is *v1.CronJob")
}

func TestHandleOutsideItsOwnExtentIsALoggedNoop(t *testing.T) {
	getErrors := captureErrors(t)
	ctx, ctxObject, _, patchStatus, events, _ := queueFixture(t, newMyObject(), nil)
	h := Of(ctxObject)
	other := Of(ctxObject)

	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			h.Update(ctx, func(o *MyObject) { o.Status.ObservedGeneration = 1 })
			return ctx
		}),
	))
	state.Run(ctx, other.Batched(patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			h.Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue})
			return ctx
		}),
	))

	require.Empty(t, *events)
	errs := getErrors()
	require.Len(t, errs, 2)
	require.Contains(t, errs[0].Error(), "status.Handle.Update called outside")
	require.Contains(t, errs[1].Error(), `status.Handle.Set("Ready") called outside`)
}

// Charts name states after the functions that build them; a Handle's steps
// must be named exactly as the package-level ones are.
func TestHandleStepsAreNamedLikeThePackageLevelOnes(t *testing.T) {
	ctx, ctxObject, _, patchStatus, _, _ := queueFixture(t, newMyObject(), nil)
	h := Of(ctxObject)

	name := func(step state.NewStep) string {
		ctx := state.WithStepNameCapture(ctx)
		state.Run(ctx, step)
		return state.CapturedStepName(ctx)
	}
	require.Equal(t, "Flush", name(Flush(ctxObject, patchStatus)))
	require.Equal(t, "Flush", name(h.Batched(patchStatus, h.Flush(patchStatus))))
	require.Equal(t, name(Batched(ctxObject, patchStatus)), name(h.Batched(patchStatus)))
	require.Equal(t, name(Batched(ctxObject, patchStatus, Flush(ctxObject, patchStatus))),
		name(h.Batched(patchStatus, h.Flush(patchStatus))))
}
