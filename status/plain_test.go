package status

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

func TestBatchedWithoutConditions(t *testing.T) {
	cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "cj", ResourceVersion: "7"}}
	ctxObject := typedctx.WithDefault[*batchv1.CronJob](nil)
	ctx := ctxObject.WithValue(t.Context(), cj)

	var patched []*batchv1.CronJob
	patchStatus := func(_ context.Context, o *batchv1.CronJob) error {
		patched = append(patched, o)
		return nil
	}

	var pending *batchv1.CronJob
	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			Update(ctx, func(o *batchv1.CronJob) { o.Status.LastScheduleTime = &metav1.Time{} })
			pending = Pending(ctx, ctxObject)
			return ctx
		}),
	))

	require.NotNil(t, pending.Status.LastScheduleTime)
	require.Nil(t, cj.Status.LastScheduleTime, "the context object must not be mutated")
	require.Len(t, patched, 1)
	require.NotNil(t, patched[0].Status.LastScheduleTime)
	require.Equal(t, "7", patched[0].ResourceVersion)
}

func TestSetOnObjectWithoutConditionsIsReported(t *testing.T) {
	getErrors := captureErrors(t)
	cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "cj"}}
	ctxObject := typedctx.WithDefault[*batchv1.CronJob](nil)
	ctx := ctxObject.WithValue(t.Context(), cj)

	patchCount := 0
	state.Run(ctx, Batched(ctxObject, func(context.Context, *batchv1.CronJob) error {
		patchCount++
		return nil
	},
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue})
			Remove(ctx, "Ready")
			return ctx
		}),
	))

	require.Equal(t, 0, patchCount)
	errs := getErrors()
	require.Len(t, errs, 2)
	require.Contains(t, errs[0].Error(), `status.Set("Ready")`)
	require.Contains(t, errs[1].Error(), `status.Remove("Ready")`)
}
