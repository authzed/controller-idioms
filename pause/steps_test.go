package pause

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// DeepCopyObject implements runtime.Object so MyObject satisfies
// CopyableStatusObject, letting Pause and SelfPause copy it before mutating.
func (o *MyObject) DeepCopyObject() runtime.Object {
	c := *o
	c.ObjectMeta = *o.DeepCopy()
	if o.Status != nil {
		statusCopy := *o.Status
		statusCopy.Conditions = append([]metav1.Condition(nil), o.Status.Conditions...)
		c.Status = &statusCopy
	}
	return &c
}

func TestPauseStep(t *testing.T) {
	const pauseLabelKey = "com.my-controller/controller-paused"
	tests := []struct {
		name                  string
		obj                   *MyObject
		patchError            error
		expectNext            bool
		expectPatch           bool
		expectDone            bool
		expectAPIErr          bool
		expectPausedCondition bool
	}{
		{
			name: "pauses when label found",
			obj: &MyObject{
				Labels: map[string]string{pauseLabelKey: ""},
				Status: &MyObjectStatus{
					Conditions: []metav1.Condition{},
				},
			},
			expectPatch:           true,
			expectDone:            true,
			expectPausedCondition: true,
		},
		{
			name: "no patch when already paused",
			obj: func() *MyObject {
				o := &MyObject{
					Labels: map[string]string{pauseLabelKey: ""},
					Status: &MyObjectStatus{
						Conditions: []metav1.Condition{},
					},
				}
				o.SetStatusCondition(NewPausedCondition(pauseLabelKey))
				return o
			}(),
			expectDone:            true,
			expectPausedCondition: true,
		},
		{
			name: "requeues on patch error while pausing",
			obj: &MyObject{
				Labels: map[string]string{pauseLabelKey: ""},
				Status: &MyObjectStatus{
					Conditions: []metav1.Condition{},
				},
			},
			patchError:            errors.New("boom"),
			expectPatch:           true,
			expectAPIErr:          true,
			expectPausedCondition: true,
		},
		{
			name: "continues when unpaused and no condition",
			obj: &MyObject{
				Status: &MyObjectStatus{
					Conditions: []metav1.Condition{},
				},
			},
			expectNext: true,
		},
		{
			name: "removes stale paused condition then continues",
			obj: func() *MyObject {
				o := &MyObject{
					Status: &MyObjectStatus{
						Conditions: []metav1.Condition{},
					},
				}
				o.SetStatusCondition(NewPausedCondition(pauseLabelKey))
				return o
			}(),
			expectPatch: true,
			expectNext:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctxObject := typedctx.WithDefault[*MyObject](nil)
			fakeQueue := &fake.FakeInterface{}
			patched := false
			var patchedObj *MyObject

			ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), fakeQueue)
			ctx = ctxObject.WithValue(ctx, tt.obj)

			nextRan := false
			pipeline := state.Sequence(
				Pause(pauseLabelKey, typedctx.AsCtxKey(ctxObject), func(_ context.Context, o *MyObject) error {
					patched = true
					patchedObj = o
					return tt.patchError
				}),
				state.Do(func(ctx context.Context) context.Context {
					nextRan = true
					return ctx
				}),
			)
			state.Run(ctx, pipeline)

			require.Equal(t, tt.expectNext, nextRan)
			require.Equal(t, tt.expectPatch, patched)
			require.Equal(t, tt.expectDone, fakeQueue.DoneCallCount() == 1)
			require.Equal(t, tt.expectAPIErr, fakeQueue.RequeueAPIErrCallCount() == 1)
			// Pause mutates a deep copy, never tt.obj itself, so the final
			// observed condition state comes from the patched copy when a
			// patch happened, or from tt.obj otherwise (e.g. the "already
			// paused" case, where the condition was present before Pause ran
			// and Pause never patches).
			effective := tt.obj
			if patchedObj != nil {
				effective = patchedObj
				require.NotSame(t, tt.obj, patchedObj, "patchStatus must receive a copy, not the cached object")
			}
			hasPaused := effective.FindStatusCondition(ConditionTypePaused) != nil
			require.Equal(t, tt.expectPausedCondition, hasPaused)
		})
	}
}

// TestPauseStepWithCtxKey exercises Pause with a github.com/authzed/ctxkey
// key (rather than a typedctx key) to prove the object context interfaces are
// satisfied by both libraries.
func TestPauseStepWithCtxKey(t *testing.T) {
	const pauseLabelKey = "com.my-controller/controller-paused"
	obj := &MyObject{
		Labels: map[string]string{pauseLabelKey: ""},
		Status: &MyObjectStatus{
			Conditions: []metav1.Condition{},
		},
	}

	ctxObject := ctxkey.New[*MyObject]()
	fakeQueue := &fake.FakeInterface{}
	patched := false
	var patchedObj *MyObject

	ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), fakeQueue)
	ctx = ctxObject.Set(ctx, obj)

	pipeline := Pause(pauseLabelKey, ctxObject, func(_ context.Context, o *MyObject) error {
		patched = true
		patchedObj = o
		return nil
	})
	state.Run(ctx, pipeline)

	require.True(t, patched)
	require.Equal(t, 1, fakeQueue.DoneCallCount())
	require.NotSame(t, obj, patchedObj, "patchStatus must receive a copy, not the cached object")
	require.Nil(t, obj.FindStatusCondition(ConditionTypePaused), "the cached object must not be mutated")
	require.NotNil(t, patchedObj.FindStatusCondition(ConditionTypePaused))
}

func TestPauseUnpauseContinuesWithWrittenObject(t *testing.T) {
	const pauseLabelKey = "com.my-controller/controller-paused"
	cached := &MyObject{Status: &MyObjectStatus{Conditions: []metav1.Condition{}}}
	cached.SetStatusCondition(NewPausedCondition(pauseLabelKey))

	ctxObject := ctxkey.New[*MyObject]()
	fakeQueue := &fake.FakeInterface{}
	ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), fakeQueue)
	ctx = ctxObject.Set(ctx, cached)

	var seen *MyObject
	pipeline := state.Sequence(
		Pause(pauseLabelKey, ctxObject, func(_ context.Context, o *MyObject) error {
			o.Status.ObservedGeneration = 7
			return nil
		}),
		state.Do(func(ctx context.Context) context.Context {
			seen = ctxObject.MustValue(ctx)
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.NotNil(t, seen)
	require.Nil(t, seen.FindStatusCondition(ConditionTypePaused))
	require.EqualValues(t, 7, seen.Status.ObservedGeneration)
	require.NotNil(t, cached.FindStatusCondition(ConditionTypePaused), "the cached object must not be mutated")
}

// TestPauseDoesNotMutateCachedObject is a regression test for a fetch-shaped
// scenario: the object placed in ctx stands in for one read from an
// informer cache (as resource.Fetch would set it), and must not be mutated when
// Pause's paused branch runs. Only the copy handed to patchStatus may carry
// the new condition.
func TestPauseDoesNotMutateCachedObject(t *testing.T) {
	const pauseLabelKey = "com.my-controller/controller-paused"
	cached := &MyObject{
		Labels: map[string]string{pauseLabelKey: ""},
		Status: &MyObjectStatus{
			Conditions: []metav1.Condition{},
		},
	}

	ctxObject := typedctx.WithDefault[*MyObject](nil)
	fakeQueue := &fake.FakeInterface{}
	var patchedObj *MyObject

	// ctxObject.WithValue mirrors how resource.Fetch stashes a cache hit into
	// context for downstream steps.
	ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), fakeQueue)
	ctx = ctxObject.WithValue(ctx, cached)

	pipeline := Pause(pauseLabelKey, typedctx.AsCtxKey(ctxObject), func(_ context.Context, o *MyObject) error {
		patchedObj = o
		return nil
	})
	state.Run(ctx, pipeline)

	require.NotNil(t, patchedObj)
	require.NotSame(t, cached, patchedObj, "patchStatus must receive a copy, not the cached object")
	require.Nil(t, cached.FindStatusCondition(ConditionTypePaused), "the original cached object's conditions must be unchanged")
	require.NotNil(t, patchedObj.FindStatusCondition(ConditionTypePaused), "the copy handed to patchStatus must carry the new condition")
}

func TestSelfPauseStep(t *testing.T) {
	const pauseLabelKey = "com.my-controller/controller-paused"
	const ownerUID = "owner-uid"
	tests := []struct {
		name                string
		statusPatchErr      error
		patchErr            error
		expectRequeueErr    bool
		expectRequeueAPIErr bool
		expectDone          bool
		expectLabelAdded    bool
		expectCondition     bool
	}{
		{
			name:             "succeeds when both patches succeed",
			expectDone:       true,
			expectLabelAdded: true,
			expectCondition:  true,
		},
		{
			name:             "requeues on status patch error",
			statusPatchErr:   errors.New("status patch failed"),
			expectRequeueErr: true,
			expectLabelAdded: false,
			expectCondition:  true,
		},
		{
			name:                "requeues on label patch error",
			patchErr:            errors.New("label patch failed"),
			expectRequeueAPIErr: true,
			expectLabelAdded:    true,
			expectCondition:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctxObject := typedctx.WithDefault[*MyObject](nil)
			fakeQueue := &fake.FakeInterface{}
			obj := &MyObject{
				Status: &MyObjectStatus{
					Conditions: []metav1.Condition{},
				},
			}
			statusPatched, patched := false, false
			var statusPatchedObj, labelPatchedObj *MyObject

			ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), fakeQueue)
			ctx = ctxObject.WithValue(ctx, obj)

			state.Run(ctx, SelfPause(pauseLabelKey, ownerUID, ctxObject,
				func(_ context.Context, o *MyObject) error { patched = true; labelPatchedObj = o; return tt.patchErr },
				func(_ context.Context, o *MyObject) error {
					statusPatched = true
					statusPatchedObj = o
					return tt.statusPatchErr
				},
			))

			require.True(t, statusPatched)
			require.Equal(t, tt.expectDone, fakeQueue.DoneCallCount() == 1)
			require.Equal(t, tt.expectRequeueErr, fakeQueue.RequeueErrCallCount() == 1)
			require.Equal(t, tt.expectRequeueAPIErr, fakeQueue.RequeueAPIErrCallCount() == 1)
			// SelfPause mutates a deep copy, never obj itself.
			require.NotSame(t, obj, statusPatchedObj, "patchStatus must receive a copy, not the cached object")
			require.Empty(t, obj.GetLabels(), "the cached object must not be mutated")
			require.Nil(t, obj.FindStatusCondition(ConditionTypePaused), "the cached object must not be mutated")

			// labelPatchedObj and statusPatchedObj are the same copy when
			// both patches ran; fall back to statusPatchedObj when the
			// label patch never happened (status patch error cases).
			final := labelPatchedObj
			if final == nil {
				final = statusPatchedObj
			}
			if tt.expectLabelAdded {
				require.Equal(t, ownerUID, final.GetLabels()[pauseLabelKey])
				require.True(t, patched)
			} else {
				require.False(t, patched)
			}
			if tt.expectCondition {
				require.NotNil(t, final.FindStatusCondition(ConditionTypePaused))
			}
		})
	}
}
