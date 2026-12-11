package handler_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/controller-idioms/conditions"
	"github.com/authzed/controller-idioms/finalizer"
	"github.com/authzed/controller-idioms/handler"
	"github.com/authzed/controller-idioms/pause"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// composedObject implements component.KubeObject (metav1.Object +
// runtime.Object) and pause.HasStatusConditions.
type composedObject struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	conditions.StatusWithConditions[*composedObjectStatus] `json:"-"`
}

type composedObjectStatus struct {
	conditions.StatusConditions `json:"conditions"`
}

func (o *composedObject) DeepCopyObject() runtime.Object {
	c := *o
	c.ObjectMeta = *o.DeepCopy()
	return &c
}

// TestStatePipelineComposition runs a realistic reconcile-shaped pipeline:
// box allocation → a BRIDGED old-style SetFinalizerHandler → native Pause →
// work that fills the box → queue.Done, and asserts that outcome recording
// flows through ambient middleware.
func TestStatePipelineComposition(t *testing.T) {
	ctxObject := typedctx.WithDefault[*composedObject](nil)
	ctxResults := typedctx.Boxed[[]string](nil)
	fakeQueue := &fake.FakeInterface{}

	obj := &composedObject{
		Name: "test", Namespace: "ns",
		Status: &composedObjectStatus{
			Conditions: []metav1.Condition{},
		},
	}

	var outcomes []state.Outcome
	ctx := state.WithAmbientMiddleware(context.Background(),
		state.AfterOutcome(func(ctx context.Context, o state.Outcome) context.Context {
			outcomes = append(outcomes, o)
			return ctx
		}))
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, fakeQueue)
	ctx = ctxObject.WithValue(ctx, obj)

	addFinalizer := func(_ context.Context, nn types.NamespacedName) (*composedObject, error) {
		refreshed := &composedObject{
			Name: nn.Name, Namespace: nn.Namespace,
			Finalizers: []string{"test.com/finalizer"},
			Status: &composedObjectStatus{
				Conditions: []metav1.Condition{},
			},
		}
		return refreshed, nil
	}

	var seenFinalizers []string
	var results []string

	state.Run(ctx, state.AmbientDispatch(
		ctxResults.BoxStep(),
		// old-style handler, unmodified, joining the pipeline via the bridge
		handler.AsStep(func(next handler.ContextHandler) handler.ContextHandler {
			return &finalizer.SetFinalizerHandler[*composedObject]{
				FinalizeableObjectCtxKey: ctxObject,
				Finalizer:                "test.com/finalizer",
				AddFinalizer:             addFinalizer,
				RequeueAPIErr: func(ctx context.Context, err error) {
					queue.NewQueueOperationsCtx().RequeueAPIErr(ctx, err)
				},
				Next: handler.NewHandler(next, "next"),
			}
		}),
		pause.Pause("example.com/paused", typedctx.AsCtxKey(ctxObject),
			func(_ context.Context, _ *composedObject) error { return nil }),
		state.Do(func(ctx context.Context) context.Context {
			// ctx threading survived the bridge: the refreshed object is visible
			seenFinalizers = ctxObject.MustValue(ctx).GetFinalizers()
			ctxResults.WithValue(ctx, []string{"worked"})
			return ctx
		}),
		state.Do(func(ctx context.Context) context.Context {
			results = ctxResults.Value(ctx)
			return ctx
		}),
		queue.Done,
	))

	require.Equal(t, []string{"test.com/finalizer"}, seenFinalizers,
		"bridged handler's ctx modification must reach downstream steps")
	require.Equal(t, []string{"worked"}, results, "box write must be visible downstream")
	require.Equal(t, 1, fakeQueue.DoneCallCount())

	require.NotEmpty(t, outcomes)
	last := outcomes[len(outcomes)-1]
	require.Equal(t, state.OutcomeTerminated, last.Kind)
	require.Equal(t, "done", last.Detail,
		"queue.Done's RecordTermination must be visible to outcome middleware")
}
