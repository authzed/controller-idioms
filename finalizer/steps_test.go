package finalizer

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

type finalizableObject struct {
	metav1.TypeMeta
	metav1.ObjectMeta
}

func (o *finalizableObject) DeepCopyObject() runtime.Object {
	c := *o
	c.ObjectMeta = *o.DeepCopy()
	return &c
}

func TestSetFinalizerStep(t *testing.T) {
	now := metav1.Now()
	tests := []struct {
		name         string
		obj          *finalizableObject
		addError     error
		expectAdd    bool
		expectNext   bool
		expectAPIErr bool
		// the object downstream steps observe has the finalizer
		expectFinalizerDownstream bool
	}{
		{
			name:                      "adds missing finalizer and threads refreshed object",
			obj:                       &finalizableObject{Name: "a", Namespace: "ns"},
			expectAdd:                 true,
			expectNext:                true,
			expectFinalizerDownstream: true,
		},
		{
			// add decides whether the finalizer is already there
			name: "calls add when finalizer present",
			obj: &finalizableObject{
				Name: "a", Namespace: "ns", Finalizers: []string{"test.com/finalizer"},
			},
			expectAdd:                 true,
			expectNext:                true,
			expectFinalizerDownstream: true,
		},
		{
			name: "skips when deleting",
			obj: &finalizableObject{
				Name: "a", Namespace: "ns", DeletionTimestamp: &now,
			},
			expectNext: true,
		},
		{
			name:         "requeues on add error",
			obj:          &finalizableObject{Name: "a", Namespace: "ns"},
			addError:     errors.New("boom"),
			expectAdd:    true,
			expectAPIErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := ctxkey.New[*finalizableObject]()
			fakeQueue := &fake.FakeInterface{}
			ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), fakeQueue)
			ctx = key.Set(ctx, tt.obj)

			addCalled := false
			add := func(_ context.Context, obj *finalizableObject) (*finalizableObject, error) {
				addCalled = true
				if tt.addError != nil {
					return nil, tt.addError
				}
				refreshed := &finalizableObject{
					Name: obj.Name, Namespace: obj.Namespace,
					Finalizers: []string{"test.com/finalizer"},
				}
				return refreshed, nil
			}

			nextRan := false
			var downstream *finalizableObject
			pipeline := state.Sequence(
				SetFinalizer[*finalizableObject](key, add),
				state.Do(func(ctx context.Context) context.Context {
					nextRan = true
					downstream = key.MustValue(ctx)
					return ctx
				}),
			)
			state.Run(ctx, pipeline)

			require.Equal(t, tt.expectAdd, addCalled)
			require.Equal(t, tt.expectNext, nextRan)
			require.Equal(t, tt.expectAPIErr, fakeQueue.RequeueAPIErrCallCount() == 1)
			if tt.expectNext {
				hasFinalizer := len(downstream.GetFinalizers()) > 0
				require.Equal(t, tt.expectFinalizerDownstream, hasFinalizer)
			}
		})
	}
}

// TestSetFinalizerStepWithAdaptedTypedCtxKey proves that a typedctx key
// wrapped with typedctx.AsCtxKey satisfies ObjectContext, so existing
// typedctx-based controllers can use SetFinalizer without migrating keys.
func TestSetFinalizerStepWithAdaptedTypedCtxKey(t *testing.T) {
	key := typedctx.AsCtxKey[*finalizableObject](typedctx.WithDefault[*finalizableObject](nil))
	obj := &finalizableObject{Name: "a", Namespace: "ns"}

	fakeQueue := &fake.FakeInterface{}
	ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), fakeQueue)
	ctx = key.Set(ctx, obj)

	add := func(_ context.Context, obj *finalizableObject) (*finalizableObject, error) {
		return &finalizableObject{
			Name: obj.Name, Namespace: obj.Namespace,
			Finalizers: []string{"test.com/finalizer"},
		}, nil
	}

	var downstream *finalizableObject
	pipeline := state.Sequence(
		SetFinalizer[*finalizableObject](key, add),
		state.Do(func(ctx context.Context) context.Context {
			downstream = key.MustValue(ctx)
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.NotNil(t, downstream)
	require.Contains(t, downstream.GetFinalizers(), "test.com/finalizer")
}
