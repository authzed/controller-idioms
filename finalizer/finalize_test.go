package finalizer

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/state"
)

// newFinalizeCtx wires a fake queue.Interface into ctx, returning the fake
// so its call counts can be asserted.
func newFinalizeCtx() (context.Context, *fake.FakeInterface) {
	fakeQueue := &fake.FakeInterface{}
	ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), fakeQueue)
	return ctx, fakeQueue
}

// TestFinalizeSkipsWhenNotDeleting verifies that Finalize continues straight
// to next -- running none of teardown and never calling remove -- when the
// object carries no deletion timestamp.
func TestFinalizeSkipsWhenNotDeleting(t *testing.T) {
	key := ctxkey.New[*finalizableObject]()
	obj := &finalizableObject{Name: "a", Namespace: "ns"}

	ctx, ctrls := newFinalizeCtx()
	ctx = key.Set(ctx, obj)

	removeCalled := false
	remove := func(_ context.Context, _ *finalizableObject) (*finalizableObject, error) {
		removeCalled = true
		return obj, nil
	}

	teardownCalled := false
	teardown := state.Do(func(ctx context.Context) context.Context {
		teardownCalled = true
		return ctx
	})

	nextCalled := false
	pipeline := state.Sequence(
		Finalize[*finalizableObject](key, remove, teardown),
		state.Do(func(ctx context.Context) context.Context {
			nextCalled = true
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.False(t, teardownCalled, "teardown must not run when the object is not being deleted")
	require.False(t, removeCalled, "remove must not run when the object is not being deleted")
	require.True(t, nextCalled, "Finalize must continue past when the object is not being deleted")
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
}

// TestFinalizeRemovesFinalizerAndDone verifies the full deleting path: every
// teardown step runs, remove is called with the object,
// and a successful remove queues Done and terminates without reaching next.
func TestFinalizeRemovesFinalizerAndDone(t *testing.T) {
	now := metav1.Now()
	key := ctxkey.New[*finalizableObject]()
	obj := &finalizableObject{
		Name: "a", Namespace: "ns", DeletionTimestamp: &now,
		Finalizers: []string{"test.com/finalizer"},
	}

	ctx, ctrls := newFinalizeCtx()
	ctx = key.Set(ctx, obj)

	teardownRan := false
	teardown := state.Do(func(ctx context.Context) context.Context {
		teardownRan = true
		return ctx
	})

	var removed *finalizableObject
	removeCalled := false
	remove := func(_ context.Context, o *finalizableObject) (*finalizableObject, error) {
		removeCalled = true
		removed = o
		return obj, nil
	}

	nextCalled := false
	pipeline := state.Sequence(
		Finalize[*finalizableObject](key, remove, teardown),
		state.Do(func(ctx context.Context) context.Context {
			nextCalled = true
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.True(t, teardownRan, "every teardown step must run before remove")
	require.True(t, removeCalled)
	require.Same(t, obj, removed)
	require.False(t, nextCalled, "Finalize must terminate, never falling through to next, once deleting")
	require.Equal(t, 1, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
}

// TestFinalizeTeardownTerminalStopsBeforeRemove verifies that a terminal
// step inside teardown (mirroring component.Managed.Teardown requeuing once
// it has issued deletes) stops Finalize outright: remove is never called,
// and neither next nor Done/RequeueAPIErr fire -- the terminal's own queue
// operation is the only one that ran.
func TestFinalizeTeardownTerminalStopsBeforeRemove(t *testing.T) {
	now := metav1.Now()
	key := ctxkey.New[*finalizableObject]()
	obj := &finalizableObject{
		Name: "a", Namespace: "ns", DeletionTimestamp: &now,
		Finalizers: []string{"test.com/finalizer"},
	}

	ctx, ctrls := newFinalizeCtx()
	ctx = key.Set(ctx, obj)

	teardownErr := errors.New("teardown not done yet")
	teardown := queue.RequeueErr(teardownErr)

	removeCalled := false
	remove := func(_ context.Context, _ *finalizableObject) (*finalizableObject, error) {
		removeCalled = true
		return obj, nil
	}

	nextCalled := false
	pipeline := state.Sequence(
		Finalize[*finalizableObject](key, remove, teardown),
		state.Do(func(ctx context.Context) context.Context {
			nextCalled = true
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.False(t, removeCalled, "a teardown terminal must stop Finalize before remove")
	require.False(t, nextCalled)
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
	require.Equal(t, teardownErr, ctrls.RequeueErrArgsForCall(0))
}

// TestFinalizeRemoveErrorRequeuesAPIErr verifies that an error from remove
// requeues via RequeueAPIErr and terminates without reaching next.
func TestFinalizeRemoveErrorRequeuesAPIErr(t *testing.T) {
	now := metav1.Now()
	key := ctxkey.New[*finalizableObject]()
	obj := &finalizableObject{
		Name: "a", Namespace: "ns", DeletionTimestamp: &now,
		Finalizers: []string{"test.com/finalizer"},
	}

	ctx, ctrls := newFinalizeCtx()
	ctx = key.Set(ctx, obj)

	removeErr := errors.New("boom")
	remove := func(_ context.Context, _ *finalizableObject) (*finalizableObject, error) {
		return nil, removeErr
	}

	nextCalled := false
	pipeline := state.Sequence(
		Finalize[*finalizableObject](key, remove),
		state.Do(func(ctx context.Context) context.Context {
			nextCalled = true
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.False(t, nextCalled)
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 1, ctrls.RequeueAPIErrCallCount())
	require.Equal(t, removeErr, ctrls.RequeueAPIErrArgsForCall(0))
}
