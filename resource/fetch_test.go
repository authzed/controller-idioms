package resource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/ctxkey"

	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/state"
)

var (
	ctxFetchNN     = ctxkey.New[types.NamespacedName]()
	ctxFetchTarget = ctxkey.New[*corev1.ConfigMap]()
)

// newFetchResource builds a Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]
// over a fresh fake dynamic client. seed, if non-nil, is called with a
// cache-less Resource over the SAME client before the watched Cache is
// constructed, so that any Apply calls it makes are reflected in the
// Cache's initial list -- avoiding any need to wait for watch events to
// propagate. Mirrors adopt/steps_test.go's newStepsResource.
func newFetchResource(
	t *testing.T,
	seed func(seed *Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]),
) (*Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration], dynamic.Interface, func()) {
	t.Helper()

	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme)

	conv := Conventions{FieldManager: "test-controller"}

	seedResource := New[*corev1.ConfigMap](conv, nil, client, configMapGVR, newConfigMapPatch)
	if seed != nil {
		seed(seedResource)
	}

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	waitForSync(t, cache)

	b := New(conv, cache, client, configMapGVR, newConfigMapPatch)
	return b, client, cache.Close
}

// newFetchCtx wires nn and a fake queue.Interface into ctx, returning the
// fake so its call counts can be asserted. Mirrors adopt/steps_test.go's
// newStepsCtx.
func newFetchCtx(nn types.NamespacedName) (context.Context, *queuefake.FakeInterface) {
	ctx := context.Background()
	ctx = ctxFetchNN.Set(ctx, nn)
	ctrls := &queuefake.FakeInterface{}
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ctrls)
	return ctx, ctrls
}

// TestFetchHitSetsKeyAndContinues verifies that Fetch, given a nn present in
// the Resource's cache, sets into to the found object and continues to the
// next step -- without touching the queue at all.
func TestFetchHitSetsKeyAndContinues(t *testing.T) {
	nn := types.NamespacedName{Namespace: "ns", Name: "present-cm"}

	b, _, closeCache := newFetchResource(t, func(seed *Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
		_, err := seed.Apply(context.Background(), nn, seed.NewPatch(nn).WithData(map[string]string{"k": "v"}), "test-controller", true)
		require.NoError(t, err)
	})
	defer closeCache()

	ctx, ctrls := newFetchCtx(nn)

	nextCalled := false
	var seen *corev1.ConfigMap
	pipeline := state.Sequence(Fetch(b, ctxFetchNN, ctxFetchTarget), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		seen = ctxFetchTarget.MustValue(ctx)
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.True(t, nextCalled, "next step should run on a cache hit")
	require.NotNil(t, seen)
	require.Equal(t, nn.Name, seen.GetName())
	require.Equal(t, "v", seen.Data["k"])
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueCallCount())
}

// TestFetchMissingTerminatesWithDoneByDefault verifies that Fetch's default
// (no options) behavior on a nn absent from the cache is to call
// queue.NewQueueOperationsCtx().Done and terminate the pipeline, without
// running the next step -- correct when the missing object's eventual watch
// event will requeue the owner on its own.
func TestFetchMissingTerminatesWithDoneByDefault(t *testing.T) {
	nn := types.NamespacedName{Namespace: "ns", Name: "missing-cm"}

	b, _, closeCache := newFetchResource(t, nil)
	defer closeCache()

	ctx, ctrls := newFetchCtx(nn)

	nextCalled := false
	pipeline := state.Sequence(Fetch(b, ctxFetchNN, ctxFetchTarget), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled, "next step should not run when Fetch terminates on a miss")
	require.Equal(t, 1, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueCallCount())
}

// TestFetchMissingRequeuesWithOption verifies that Fetch's RequeueIfMissing
// option, on a nn absent from the cache, calls
// queue.NewQueueOperationsCtx().Requeue instead of Done, and still
// terminates the pipeline -- for use when the missing object's absence must
// be polled for rather than relying on a watch event to requeue the owner.
func TestFetchMissingRequeuesWithOption(t *testing.T) {
	nn := types.NamespacedName{Namespace: "ns", Name: "missing-cm"}

	b, _, closeCache := newFetchResource(t, nil)
	defer closeCache()

	ctx, ctrls := newFetchCtx(nn)

	nextCalled := false
	pipeline := state.Sequence(Fetch(b, ctxFetchNN, ctxFetchTarget, RequeueIfMissing()), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled, "next step should not run when Fetch terminates on a miss")
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 1, ctrls.RequeueCallCount())
}

// TestFetchMissingContinuesWithOptionWithoutSettingKey verifies that Fetch's
// ContinueIfMissing option, on a nn absent from the cache, continues to the
// next step without calling either queue operation and without setting
// into -- downstream steps must guard any use of into with state.When (or
// an equivalent check).
func TestFetchMissingContinuesWithOptionWithoutSettingKey(t *testing.T) {
	nn := types.NamespacedName{Namespace: "ns", Name: "missing-cm"}

	b, _, closeCache := newFetchResource(t, nil)
	defer closeCache()

	ctx, ctrls := newFetchCtx(nn)

	nextCalled := false
	var gotValue bool
	pipeline := state.Sequence(Fetch(b, ctxFetchNN, ctxFetchTarget, ContinueIfMissing()), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		_, gotValue = ctxFetchTarget.Value(ctx)
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.True(t, nextCalled, "next step should run when Fetch takes the ContinueIfMissing path")
	require.False(t, gotValue, "into should not have been set")
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueCallCount())
}
