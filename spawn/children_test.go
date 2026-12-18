package spawn

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/finalizer"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/state"
)

var ctxChildrenOwner = ctxkey.New[types.NamespacedName]()

// callLog is a concurrency-safe append-only log, used to assert ordering
// (e.g. that an old child is stopped before the new one starts) across
// goroutines.
type callLog struct {
	mu  sync.Mutex
	log []string
}

func (c *callLog) add(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, s)
}

func (c *callLog) get() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.log...)
}

// fakeChild is a Child whose Stop call is recorded (call count, the context
// it was given, and -- via log, if set -- its position relative to other
// calls) for assertions.
type fakeChild struct {
	mu        sync.Mutex
	stopCalls int
	stopCtx   context.Context // captured for test assertions only
	log       *callLog
	label     string
}

func (f *fakeChild) Stop(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	f.stopCtx = ctx
	if f.log != nil {
		f.log.add("stop:" + f.label)
	}
}

func (f *fakeChild) stopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopCalls
}

func newChildrenCtx(owner types.NamespacedName) (context.Context, *queuefake.FakeInterface) {
	ctx := ctxChildrenOwner.Set(context.Background(), owner)
	ctrls := &queuefake.FakeInterface{}
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ctrls)
	return ctx, ctrls
}

func runNext(ctx context.Context, t *testing.T, step state.NewStep) bool {
	t.Helper()
	nextCalled := false
	pipeline := state.Sequence(step, state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)
	return nextCalled
}

// TestEnsureStartsWhenAbsent verifies that Ensure starts a child and records
// it in the registry when no child is running for the owner.
func TestNewChildrenPanicsOnNilArgument(t *testing.T) {
	spec := func(context.Context) (string, error) { return "", nil }
	start := func(context.Context, string) (Child, error) { return &fakeChild{}, nil }

	require.PanicsWithValue(t, "spawn.NewChildren: nil owner", func() {
		NewChildren(nil, NewRegistry(), spec, start)
	})
	require.PanicsWithValue(t, "spawn.NewChildren: nil registry", func() {
		NewChildren(ctxChildrenOwner, nil, spec, start)
	})
	require.PanicsWithValue(t, "spawn.NewChildren: nil spec", func() {
		NewChildren[string](ctxChildrenOwner, NewRegistry(), nil, start)
	})
	require.PanicsWithValue(t, "spawn.NewChildren: nil start", func() {
		NewChildren(ctxChildrenOwner, NewRegistry(), spec, nil)
	})
}

func TestEnsureStartsWhenAbsent(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	startCalls := 0
	child := &fakeChild{label: "first"}
	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v1", nil },
		start: func(context.Context, string) (Child, error) {
			startCalls++
			return child, nil
		},
	}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Ensure())

	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 1, startCalls)

	snap := registry.Snapshot()
	require.Len(t, snap, 1)
	require.Equal(t, owner, snap[0].Owner)
	require.Equal(t, c.hasherFor().Hash("spec-v1"), snap[0].Hash)
}

// TestSharedRegistryKeepsChildrenApart verifies that two Children sharing a
// Registry each keep their own child for the same owner: neither Ensure
// stops or replaces the other's child, and Teardown stops only its own.
func TestSharedRegistryKeepsChildrenApart(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	newChildren := func(child *fakeChild, spec string) *Children[string] {
		return NewChildren(ctxChildrenOwner, registry,
			func(context.Context) (string, error) { return spec, nil },
			func(context.Context, string) (Child, error) { return child, nil })
	}
	childA, childB := &fakeChild{label: "a"}, &fakeChild{label: "b"}
	a, b := newChildren(childA, "spec-a"), newChildren(childB, "spec-b")

	ctx, _ := newChildrenCtx(owner)
	for range 2 {
		require.True(t, runNext(ctx, t, a.Ensure()))
		require.True(t, runNext(ctx, t, b.Ensure()))
	}
	require.Len(t, registry.Snapshot(), 2)
	require.Equal(t, 0, childA.stopCalls)
	require.Equal(t, 0, childB.stopCalls)

	require.True(t, runNext(ctx, t, a.Teardown()))
	require.Equal(t, 1, childA.stopCalls)
	require.Equal(t, 0, childB.stopCalls)
	require.Same(t, childB, registeredChild(t, b, owner))
}

// TestEnsureNoOpsOnSameHash verifies that Ensure does not call Start again,
// and does not stop the running child, when the spec hash is unchanged.
func TestEnsureNoOpsOnSameHash(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v1", nil },
	}

	existing := &fakeChild{label: "existing"}
	registry.set(entryKey{c, owner}, existing, c.hasherFor().Hash("spec-v1"))

	startCalls := 0
	c.start = func(context.Context, string) (Child, error) {
		startCalls++
		return &fakeChild{}, nil
	}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Ensure())

	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, startCalls, "Start must not be called again for an unchanged spec")
	require.Equal(t, 0, existing.stopCount(), "the running child must not be stopped for an unchanged spec")

	snap := registry.Snapshot()
	require.Len(t, snap, 1)
	require.Same(t, existing, registeredChild(t, c, owner), "the same child should still be recorded")
}

// registeredChild reaches into c's registry to fetch the raw Child recorded
// for owner, for identity assertions require.Same needs (Info itself
// doesn't expose the Child, deliberately -- see Info's doc).
func registeredChild(t *testing.T, c *Children[string], owner types.NamespacedName) Child {
	t.Helper()
	e, ok := c.registry.get(entryKey{c, owner})
	require.True(t, ok, "expected a registry entry for %s", owner)
	return e.child
}

// TestEnsureRestartsOnHashChange verifies that Ensure stops the old child
// before starting the new one when the spec hash changes, and that the
// registry ends up pointing at the new child under the new hash.
func TestEnsureRestartsOnHashChange(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	log := &callLog{}
	old := &fakeChild{label: "old", log: log}

	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v2", nil },
	}
	registry.set(entryKey{c, owner}, old, c.hasherFor().Hash("spec-v1"))

	newChild := &fakeChild{label: "new", log: log}
	c.start = func(context.Context, string) (Child, error) {
		log.add("start:new")
		return newChild, nil
	}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Ensure())

	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 1, old.stopCount())
	require.Equal(t, []string{"stop:old", "start:new"}, log.get(), "the old child must be stopped before the new one starts")

	snap := registry.Snapshot()
	require.Len(t, snap, 1)
	require.Equal(t, c.hasherFor().Hash("spec-v2"), snap[0].Hash)
	require.Same(t, newChild, registeredChild(t, c, owner))
}

// TestEnsureStartPlainErrorRequeuesErr verifies that a plain (non-API-status)
// error from Start requeues via RequeueErr, stops the pipeline, and leaves
// no registry entry.
func TestEnsureStartPlainErrorRequeuesErr(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	startErr := errors.New("simulated start failure")
	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v1", nil },
		start: func(context.Context, string) (Child, error) {
			return nil, startErr
		},
	}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Ensure())

	require.False(t, nextCalled)
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
	require.Equal(t, startErr, ctrls.RequeueErrArgsForCall(0))
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	require.Empty(t, registry.Snapshot(), "a failed Start must leave no registry entry")
}

// TestEnsureReplaceStartErrorLeavesNoEntry is the dead-entry regression
// test: when Ensure is replacing a child (hash changed), the old entry is
// removed before Start runs; if the new Start then fails, the registry must
// not be left with either the old (now-stopped) child or a partial new
// entry -- otherwise a later Ensure or Teardown could operate on a child
// that no longer exists.
func TestEnsureReplaceStartErrorLeavesNoEntry(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	old := &fakeChild{label: "old"}
	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v2", nil },
	}
	registry.set(entryKey{c, owner}, old, c.hasherFor().Hash("spec-v1"))

	startErr := errors.New("simulated replacement start failure")
	c.start = func(context.Context, string) (Child, error) {
		return nil, startErr
	}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Ensure())

	require.False(t, nextCalled)
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
	require.Equal(t, 1, old.stopCount(), "the old child must still be stopped before the failed replacement")
	require.Empty(t, registry.Snapshot(), "no entry -- old or new -- may remain after a failed replacement")
}

// TestEnsureStartAPIStatusErrorRoutesToRequeueAPIErr verifies that a Start
// error satisfying apierrors.APIStatus routes through RequeueAPIErr rather
// than RequeueErr, mirroring component.Managed's Build error routing.
func TestEnsureStartAPIStatusErrorRoutesToRequeueAPIErr(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	apiErr := apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Service").GroupKind(), "test", nil)
	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v1", nil },
		start: func(context.Context, string) (Child, error) {
			return nil, apiErr
		},
	}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Ensure())

	require.False(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 1, ctrls.RequeueAPIErrCallCount())
	require.Equal(t, apiErr, ctrls.RequeueAPIErrArgsForCall(0))
	require.Empty(t, registry.Snapshot())
}

// TestEnsureStartAPIStatusErrorRequeuesRateLimited verifies the effect
// RequeueAPIErr routing is meant to achieve: an API status error (Invalid)
// from Start requeues rate-limited and never ends the pass via Done. This
// wires the real queue.Operations into context, mirroring component's
// TestEnsureBuildAPIStatusErrorRequeuesRateLimited.
func TestEnsureStartAPIStatusErrorRequeuesRateLimited(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	apiErr := apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Service").GroupKind(), "test", nil)
	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v1", nil },
		start: func(context.Context, string) (Child, error) {
			return nil, apiErr
		},
	}

	var doneCalls int
	var requeueDurations []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = ctxChildrenOwner.Set(ctx, owner)
	ops := queue.NewOperations(func() { doneCalls++ }, func(d time.Duration) { requeueDurations = append(requeueDurations, d) }, cancel)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ops)

	state.Run(ctx, c.Ensure())

	require.Zero(t, doneCalls, "an API status error must never end the pass via Done")
	require.Equal(t, []time.Duration{0}, requeueDurations)
}

// TestEnsureSpecErrorRequeuesErr verifies that a Spec error stops the
// pipeline via RequeueErr, before Start is ever consulted.
func TestEnsureSpecErrorRequeuesErr(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	specErr := errors.New("simulated spec failure")
	startCalled := false
	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec: func(context.Context) (string, error) {
			return "", specErr
		},
		start: func(context.Context, string) (Child, error) {
			startCalled = true
			return &fakeChild{}, nil
		},
	}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Ensure())

	require.False(t, nextCalled)
	require.False(t, startCalled)
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
	require.Equal(t, specErr, ctrls.RequeueErrArgsForCall(0))
	require.Empty(t, registry.Snapshot())
}

// TestTeardownStopsAndRemovesThenContinues verifies that Teardown stops the
// running child, removes its registry entry, and continues the pipeline in
// the same pass -- since Child.Stop is synchronous, there is nothing left
// to wait for on a later reconcile.
func TestTeardownStopsAndRemovesThenContinues(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	child := &fakeChild{label: "running"}
	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
	}
	registry.set(entryKey{c, owner}, child, "some-hash")

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Teardown())

	require.True(t, nextCalled, "Teardown continues in the same pass once Stop returns")
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueCallCount())
	require.Equal(t, 1, child.stopCount())
	require.NotNil(t, child.stopCtx, "Stop must be given a context")
	require.Empty(t, registry.Snapshot())
}

// TestTeardownAbsentContinues verifies that Teardown continues without
// error when there is no child recorded for the owner.
func TestTeardownAbsentContinues(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
	}

	ctx, ctrls := newChildrenCtx(owner)
	nextCalled := runNext(ctx, t, c.Teardown())

	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueCallCount())
}

// TestEnsureConcurrentForDifferentOwners exercises Ensure from two
// goroutines against a shared Registry for two different owners, under
// -race, to verify the Registry itself -- not any pipeline-level locking --
// is what makes concurrent use across owners safe.
func TestEnsureConcurrentForDifferentOwners(t *testing.T) {
	registry := NewRegistry()
	ownerA := types.NamespacedName{Namespace: "ns", Name: "a"}
	ownerB := types.NamespacedName{Namespace: "ns", Name: "b"}

	newChildren := func() *Children[string] {
		return &Children[string]{
			owner:    ctxChildrenOwner,
			registry: registry,
			spec:     func(context.Context) (string, error) { return "spec", nil },
			start: func(context.Context, string) (Child, error) {
				return &fakeChild{}, nil
			},
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	for _, owner := range []types.NamespacedName{ownerA, ownerB} {
		go func(owner types.NamespacedName) {
			defer wg.Done()
			c := newChildren()
			ctx, _ := newChildrenCtx(owner)
			state.Run(ctx, c.Ensure())
		}(owner)
	}
	wg.Wait()

	snap := registry.Snapshot()
	require.Len(t, snap, 2)
	owners := map[types.NamespacedName]bool{}
	for _, i := range snap {
		owners[i.Owner] = true
	}
	require.True(t, owners[ownerA])
	require.True(t, owners[ownerB])
}

// TestSnapshotReflectsRunningChildren verifies that Snapshot reports exactly
// the owners and hashes currently recorded, and updates as entries are
// added and removed.
func TestSnapshotReflectsRunningChildren(t *testing.T) {
	registry := NewRegistry()
	require.Empty(t, registry.Snapshot())

	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry.set(entryKey{owner: owner}, &fakeChild{}, "hash-1")

	snap := registry.Snapshot()
	require.Len(t, snap, 1)
	require.Equal(t, owner, snap[0].Owner)
	require.Equal(t, "hash-1", snap[0].Hash)

	registry.remove(entryKey{owner: owner})
	require.Empty(t, registry.Snapshot())
}

// TestTeardownComposesWithFinalize verifies the documented composition: on a
// deleting object, finalizer.Finalize runs Children.Teardown before removing
// the finalizer, so the child is stopped first. *corev1.Pod already
// satisfies component.KubeObject, so it stands in directly for the owner
// object finalizer.Finalize operates on.
func TestTeardownComposesWithFinalize(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
	}
	child := &fakeChild{label: "doomed"}
	registry.set(entryKey{c, owner}, child, "some-hash")

	now := metav1.Now()
	obj := &corev1.Pod{}
	obj.Name = owner.Name
	obj.Namespace = owner.Namespace
	obj.DeletionTimestamp = &now
	obj.Finalizers = []string{"example.com/finalizer"}

	objKey := ctxkey.New[*corev1.Pod]()

	removeCalled := false
	remove := func(_ context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
		removeCalled = true
		got := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
		require.Equal(t, owner, got)
		require.Equal(t, 1, child.stopCount(), "the child must already be stopped when the finalizer is removed")
		return obj, nil
	}

	ctx, ctrls := newChildrenCtx(owner)
	ctx = objKey.Set(ctx, obj)

	pipeline := state.Sequence(
		finalizer.Finalize[*corev1.Pod](objKey, remove, c.Teardown()),
	)
	state.Run(ctx, pipeline)

	require.Equal(t, 1, child.stopCount(), "the child must be stopped before the finalizer is removed")
	require.True(t, removeCalled)
	require.Empty(t, registry.Snapshot())
	require.Equal(t, 1, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
}

// TestEnsureSameOwnerConcurrentIsAtomic verifies that two concurrent Ensure
// calls for the SAME owner cannot both "win" the check-then-start race that
// used to be possible when check, start, and record were separate,
// individually-locked Registry calls: the Registry's per-owner locking must
// serialize the whole sequence, so at most one child ends up started but
// not tracked -- and that child, if any, must have been stopped. Start
// sleeps briefly to widen the window a broken implementation would race in.
func TestEnsureSameOwnerConcurrentIsAtomic(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	var mu sync.Mutex
	var started []*fakeChild

	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v1", nil },
		start: func(context.Context, string) (Child, error) {
			// Widen the window between the existence check and the
			// registry record so broken per-owner serialization has a
			// chance to let both goroutines through.
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			child := &fakeChild{label: strconv.Itoa(len(started))}
			started = append(started, child)
			return child, nil
		},
	}

	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			ctx, _ := newChildrenCtx(owner)
			state.Run(ctx, c.Ensure())
		}()
	}
	wg.Wait()

	snap := registry.Snapshot()
	require.Len(t, snap, 1, "exactly one child must end up tracked for the owner")

	mu.Lock()
	defer mu.Unlock()
	var stopped, tracked int
	for _, ch := range started {
		if ch.stopCount() > 0 {
			stopped++
		} else {
			tracked++
		}
	}
	require.Equal(t, len(started), stopped+tracked,
		"every started child must be either stopped or the one tracked child -- no live leak")
	require.LessOrEqual(t, tracked, 1, "at most one started child may remain running")
}

// TestEnsureTeardownSameOwnerConcurrentNoLeak verifies that a concurrent
// Ensure and Teardown for the SAME owner cannot race to leave a child
// running but untracked, regardless of which one the Registry's per-owner
// lock admits first: afterwards, every child ever started for the owner
// (the pre-existing one, and any Ensure starts to replace it) is either the
// child currently tracked in the Registry, or was stopped.
func TestEnsureTeardownSameOwnerConcurrentNoLeak(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	registry := NewRegistry()

	initial := &fakeChild{label: "initial"}
	c := &Children[string]{
		owner:    ctxChildrenOwner,
		registry: registry,
		spec:     func(context.Context) (string, error) { return "spec-v1", nil },
	}
	registry.set(entryKey{c, owner}, initial, c.hasherFor().Hash("spec-v1"))

	var mu sync.Mutex
	var started []*fakeChild
	c.start = func(context.Context, string) (Child, error) {
		// Widen the window between Teardown's removal and Ensure's start.
		time.Sleep(5 * time.Millisecond)
		child := &fakeChild{label: "restarted"}
		mu.Lock()
		started = append(started, child)
		mu.Unlock()
		return child, nil
	}

	ensureCtx, _ := newChildrenCtx(owner)
	teardownCtx, _ := newChildrenCtx(owner)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		state.Run(ensureCtx, c.Ensure())
	}()
	go func() {
		defer wg.Done()
		state.Run(teardownCtx, c.Teardown())
	}()
	wg.Wait()

	snap := registry.Snapshot()
	require.LessOrEqual(t, len(snap), 1, "at most one child may remain tracked")

	var tracked Child
	if len(snap) == 1 {
		e, ok := registry.get(entryKey{c, owner})
		require.True(t, ok)
		tracked = e.child
	}

	mu.Lock()
	defer mu.Unlock()
	all := append([]*fakeChild{initial}, started...)
	for _, ch := range all {
		require.True(t, tracked == Child(ch) || ch.stopCount() > 0,
			"child %q must be tracked or stopped, never leaked running", ch.label)
	}
}
