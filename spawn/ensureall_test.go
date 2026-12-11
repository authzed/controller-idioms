package spawn

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
)

// startsLogged returns Children for owner whose Start logs its label and
// returns err (a child when err is nil).
func startsLogged(log *callLog, label string, err error) *Children[string] {
	return &Children[string]{
		owner:    ctxChildrenOwner,
		registry: NewRegistry(),
		spec:     func(context.Context) (string, error) { return label, nil },
		start: func(ctx context.Context, _ string) (Child, error) {
			if ctx.Err() != nil {
				log.add("start:" + label + ":cancelled")
			} else {
				log.add("start:" + label)
			}
			if err != nil {
				return nil, err
			}
			return &fakeChild{label: label}, nil
		},
	}
}

// TestEnsureAllStartsEveryChildPastAFailure verifies that one child whose
// Start fails does not keep the children after it from starting: every
// child is attempted, the pipeline stops, and the pass requeues once with
// the failure.
func TestEnsureAllStartsEveryChildPastAFailure(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	log := &callLog{}
	startErr := errors.New("simulated start failure")
	a := startsLogged(log, "a", nil)
	b := startsLogged(log, "b", startErr)
	c := startsLogged(log, "c", nil)

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, EnsureAll(a, b, c))

	require.False(t, nextCalled, "a failed child stops the pipeline")
	require.Equal(t, []string{"start:a", "start:b", "start:c"}, log.get())
	require.Len(t, a.registry.Snapshot(), 1)
	require.Empty(t, b.registry.Snapshot())
	require.Len(t, c.registry.Snapshot(), 1)
	require.Equal(t, 1, ctrls.RequeueErrCallCount(), "one requeue for the pass")
	require.ErrorIs(t, ctrls.RequeueErrArgsForCall(0), startErr)
}

// TestEnsureAllRequeuesOnceAfterEveryStart verifies, with the real queue
// operations (each cancels the pass), that the requeue comes after the last
// child's Start: no child is started on a cancelled context, and the key is
// requeued once, rate-limited, with every failure.
func TestEnsureAllRequeuesOnceAfterEveryStart(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	log := &callLog{}
	errA, errC := errors.New("a failed"), errors.New("c failed")

	var doneCalls int
	var requeues []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = ctxChildrenOwner.Set(ctx, owner)
	ops := queue.NewOperations(func() { doneCalls++ }, func(d time.Duration) { requeues = append(requeues, d) }, cancel)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ops)

	state.Run(ctx, EnsureAll(
		startsLogged(log, "a", errA),
		startsLogged(log, "b", nil),
		startsLogged(log, "c", errC),
	))

	require.Equal(t, []string{"start:a", "start:b", "start:c"}, log.get())
	require.Zero(t, doneCalls)
	require.Equal(t, []time.Duration{0}, requeues)
	require.ErrorIs(t, ops.Error(), errA)
	require.ErrorIs(t, ops.Error(), errC)
}

// TestEnsureAllContinuesWhenEveryChildStarts verifies that EnsureAll
// continues the pipeline, without a requeue, when every child is running.
func TestEnsureAllContinuesWhenEveryChildStarts(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	log := &callLog{}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, EnsureAll(startsLogged(log, "a", nil), startsLogged(log, "b", nil)))

	require.True(t, nextCalled)
	require.Equal(t, []string{"start:a", "start:b"}, log.get())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
}

// TestEnsureAllSpecErrorDoesNotStopTheOthers verifies that a Spec error is
// one child's failure like a Start error: the others are still ensured.
func TestEnsureAllSpecErrorDoesNotStopTheOthers(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	log := &callLog{}
	specErr := errors.New("simulated spec failure")
	bad := startsLogged(log, "bad", nil)
	bad.spec = func(context.Context) (string, error) { return "", specErr }

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, EnsureAll(bad, startsLogged(log, "b", nil)))

	require.False(t, nextCalled)
	require.Equal(t, []string{"start:b"}, log.get())
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
	require.ErrorIs(t, ctrls.RequeueErrArgsForCall(0), specErr)
}
