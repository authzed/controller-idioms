package idiomtest_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	clientgotesting "k8s.io/client-go/testing"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/idiomtest"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

var configMapGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

func newConfigMapPatch(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
	return applycorev1.ConfigMap(nn.Name, nn.Namespace)
}

// TestFixtureDrivesManagedEnsure is the advertisement: it mirrors
// component/managed_test.go's TestEnsureCreatesWhenAbsent end to end, using
// the fixture instead of hand-assembling a fake client, informers.Set,
// Cache, and Resource.
func TestFixtureDrivesManagedEnsure(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "idiomtest-controller",
		ManagedLabel:          "example.com/component",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	f := idiomtest.New(t)
	svc := f.NewResource[*corev1.Service, *applycorev1.ServiceApplyConfiguration](conv, corev1.SchemeGroupVersion.WithResource("services"), func(nn types.NamespacedName) *applycorev1.ServiceApplyConfiguration {
		return applycorev1.Service(nn.Name, nn.Namespace)
	})

	ownerKey := ctxkey.New[types.NamespacedName]()
	m := component.NewManaged(svc, ownerKey, "example.com/component-hash",
		func(context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
			return applycorev1.Service("generated", owner.Namespace).
				WithLabels(map[string]string{"example.com/component": "the-component"}).
				WithSpec(applycorev1.ServiceSpec().WithType(corev1.ServiceTypeClusterIP)), nil
		}).
		WithSelector(func(context.Context) labels.Selector {
			return labels.SelectorFromSet(map[string]string{"example.com/component": "the-component"})
		})

	result := f.Run(
		state.Named("set-owner", state.Do(func(ctx context.Context) context.Context {
			return ownerKey.Set(ctx, owner)
		})),
		state.Named("ensure", m.Ensure()),
		state.Named("done", queue.Done),
	)
	result.RequireDone(t)

	u, err := f.Client().Resource(corev1.SchemeGroupVersion.WithResource("services")).
		Namespace(owner.Namespace).Get(context.Background(), "generated", metav1.GetOptions{})
	require.NoError(t, err)
	live := &corev1.Service{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, live))
	require.Equal(t, "the-component", live.GetLabels()["example.com/component"])
	require.NotEmpty(t, live.GetAnnotations()["example.com/component-hash"])
}

// TestFetchHit verifies resource.Fetch's cache-hit path via the fixture: an
// object seeded with WithObjects and visible through NewResource's cache is
// stashed into the target key and the pipeline continues.
func TestFetchHit(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "idiomtest-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	nn := types.NamespacedName{Namespace: "ns", Name: "existing"}

	f := idiomtest.New(t, idiomtest.WithObjects(&corev1.ConfigMap{
		Namespace: nn.Namespace, Name: nn.Name,
	}))
	res := f.NewResource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration](conv, configMapGVR, newConfigMapPatch)

	nnKey := ctxkey.New[types.NamespacedName]()
	intoKey := ctxkey.New[*corev1.ConfigMap]()

	var fetched *corev1.ConfigMap
	result := f.Run(
		state.Do(func(ctx context.Context) context.Context { return nnKey.Set(ctx, nn) }),
		resource.Fetch(res, nnKey, intoKey),
		state.Do(func(ctx context.Context) context.Context {
			fetched = intoKey.MustValue(ctx)
			return ctx
		}),
		queue.Done,
	)
	result.RequireDone(t)
	require.NotNil(t, fetched)
	require.Equal(t, nn.Name, fetched.GetName())
}

// TestFetchMissDefaultsToDone verifies resource.Fetch's default cache-miss
// policy via the fixture: the pipeline terminates via queue.Done without
// running any later step.
func TestFetchMissDefaultsToDone(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "idiomtest-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	missing := types.NamespacedName{Namespace: "ns", Name: "missing"}

	f := idiomtest.New(t)
	res := f.NewResource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration](conv, configMapGVR, newConfigMapPatch)

	nnKey := ctxkey.New[types.NamespacedName]()
	intoKey := ctxkey.New[*corev1.ConfigMap]()

	nextCalled := false
	result := f.Run(
		state.Do(func(ctx context.Context) context.Context { return nnKey.Set(ctx, missing) }),
		resource.Fetch(res, nnKey, intoKey),
		state.Do(func(ctx context.Context) context.Context {
			nextCalled = true
			return ctx
		}),
	)
	result.RequireDone(t)
	require.False(t, nextCalled, "Fetch should terminate the pipeline on a cache miss by default")
}

// TestFailNextDrivesRequeueErr verifies that FailNext injects a one-shot
// client failure that a step routes through queue.RequeueErr, observed both
// on f.Queue() and via RequireRequeued.
func TestFailNextDrivesRequeueErr(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "idiomtest-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owned := types.NamespacedName{Namespace: "ns", Name: "owned"}

	f := idiomtest.New(t, idiomtest.WithObjects(&corev1.ConfigMap{
		Namespace: owned.Namespace, Name: owned.Name,
	}))
	res := f.NewResource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration](conv, configMapGVR, newConfigMapPatch)

	simulated := errors.New("simulated delete failure")
	f.FailNext("delete", "configmaps", simulated)

	deleteStep := state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		if err := res.Delete(ctx, owned); err != nil {
			queue.NewQueueOperationsCtx().RequeueErr(ctx, err)
			return nil
		}
		return state.Continue(ctx, next)
	})

	result := f.Run(deleteStep)
	result.RequireRequeued(t)
	require.Equal(t, 1, f.Queue().RequeueErrCallCount())
	require.Equal(t, simulated, f.Queue().RequeueErrArgsForCall(0))
}

// TestCacheMemoization verifies that two Cache calls sharing a gvr and
// options share the same underlying informer -- proving the fixture routes
// through informers.Set's own memoization rather than building a fresh
// informer every call.
func TestCacheMemoization(t *testing.T) {
	f := idiomtest.New(t)

	c1 := f.Cache[*corev1.ConfigMap](configMapGVR)
	c2 := f.Cache[*corev1.ConfigMap](configMapGVR)
	require.Same(t, c1.Informer(), c2.Informer())

	watches := f.Set().Watches()
	require.Len(t, watches, 1)
	require.Equal(t, 2, watches[0].Holders, "two Cache calls with the same gvr+opts should share one memoized entry")
}

// TestCacheCleanupRuns verifies that Cache registers its Close via
// t.Cleanup: once the subtest that built the Cache finishes, its entry
// disappears from the owning Set.
func TestCacheCleanupRuns(t *testing.T) {
	var set *informers.Set
	t.Run("inner", func(t *testing.T) {
		f := idiomtest.New(t)
		set = f.Set()
		f.Cache[*corev1.ConfigMap](configMapGVR)
	})
	require.Empty(t, set.Watches(), "Cache's Close should have run via t.Cleanup once the subtest ended")
}

// TestCloseReleasesSetWatches verifies that Close also releases watches the
// code under test opened on f.Set() itself, not only Fixture.Cache's: a
// model test closes each run's fixture, and a controller that watches
// through the Set would otherwise leak its informers into every later run.
func TestCloseReleasesSetWatches(t *testing.T) {
	f := idiomtest.New(t)
	f.Set().Watch[*corev1.ConfigMap](f.Cluster(), configMapGVR)
	require.Len(t, f.Set().Watches(), 1)

	f.Close()
	require.Empty(t, f.Set().Watches(), "Close should release a watch opened on the fixture's Set")
}

// TestTraceContainsNamedSteps verifies that Result.Trace renders a
// non-empty Mermaid diagram naming every state.Named step the run
// dispatched.
func TestTraceContainsNamedSteps(t *testing.T) {
	f := idiomtest.New(t)

	result := f.Run(
		state.Named("first-step", state.Do(func(ctx context.Context) context.Context { return ctx })),
		state.Named("second-step", queue.Done),
	)
	result.RequireDone(t)

	trace := result.Trace()
	require.NotEmpty(t, trace)
	require.Contains(t, trace, "stateDiagram-v2")
	require.Contains(t, trace, "first-step")
	require.Contains(t, trace, "second-step")
}

// TestRequireContinued verifies RequireContinued's success path: a
// pipeline that runs off the end without touching the queue passes.
func TestRequireContinued(t *testing.T) {
	f := idiomtest.New(t)

	result := f.Run(state.Named("only-step", state.Do(func(ctx context.Context) context.Context { return ctx })))
	result.RequireContinued(t)
}

// TestRunOutcomeCollectionUnderParallel verifies that Run's outcome
// collector survives state.Parallel dispatching its branches concurrently
// (run with -race): every branch's AfterOutcome observation must land in
// Result.Outcomes without racing the others or getting dropped.
func TestRunOutcomeCollectionUnderParallel(t *testing.T) {
	f := idiomtest.New(t)

	const branchCount = 8
	branches := make([]state.NewStep, branchCount)
	for i := range branches {
		branches[i] = state.Named(fmt.Sprintf("branch-%d", i), state.Do(func(ctx context.Context) context.Context {
			return ctx
		}))
	}

	result := f.Run(
		state.Parallel(branches...),
		state.Named("done", queue.Done),
	)
	result.RequireDone(t)

	// One outcome for the Parallel step itself, one per branch (each
	// dispatched -- and observed -- on its own goroutine), and one for the
	// trailing Done step.
	require.Len(t, result.Outcomes, branchCount+2)
}

// TestFailNextInterceptsApply verifies that server-side apply flows through
// the fake's action pipeline, so FailNext("patch", ...) fails it and the
// apply is recorded in f.Actions().
func TestFailNextInterceptsApply(t *testing.T) {
	f := idiomtest.New(t)
	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cm", "namespace": "ns"},
	}}

	simulated := errors.New("simulated apply failure")
	f.FailNext("patch", "configmaps", simulated)

	ri := f.Client().Resource(configMapGVR).Namespace("ns")
	_, err := ri.Apply(t.Context(), "cm", cm, metav1.ApplyOptions{FieldManager: "m"})
	require.ErrorIs(t, err, simulated)

	// One-shot: the next apply succeeds.
	_, err = ri.Apply(t.Context(), "cm", cm, metav1.ApplyOptions{FieldManager: "m"})
	require.NoError(t, err)

	var applies int
	for _, a := range f.Actions() {
		if pa, ok := a.(clientgotesting.PatchAction); ok && pa.GetPatchType() == types.ApplyPatchType {
			applies++
		}
	}
	require.Equal(t, 2, applies)
}
