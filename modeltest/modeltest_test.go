package modeltest

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"pgregory.net/rapid"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/idiomtest"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// TestMain bounds every rapid.Check call in this package to a small example
// and step budget -- the package defaults (100 checks x 30 steps) would
// multiply out to thousands of reconcile-to-quiescence passes against a
// real fake client, which is far more than this package's tests need to
// exercise its invariants. A budget given on the command line (or through
// RAPID_CHECKS / RAPID_STEPS) is left as it is.
func TestMain(m *testing.M) {
	flag.Parse()
	given := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })
	for name, value := range map[string]string{"rapid.checks": "15", "rapid.steps": "6"} {
		env := "RAPID_" + strings.ToUpper(strings.TrimPrefix(name, "rapid."))
		if _, ok := os.LookupEnv(env); !given[name] && !ok {
			_ = flag.Set(name, value)
		}
	}
	os.Exit(m.Run())
}

var testGVR = corev1.SchemeGroupVersion.WithResource("services")

var ctxOwner = ctxkey.New[types.NamespacedName]()

func testScheme(t testing.TB) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func testConventions() resource.Conventions {
	return resource.Conventions{
		FieldManager:          "modeltest",
		ManagedLabel:          "modeltest/component",
		OwnerAnnotationPrefix: "modeltest/owned-by-",
	}
}

func testOwner() types.NamespacedName {
	return types.NamespacedName{Namespace: "test", Name: "owner"}
}

// happyPathSteps builds a Managed pipeline reconciling a single Service
// against owner -- the Service-shaped pipeline idiomtest's own doc example
// uses, model-checked here instead of asserted against by hand.
func happyPathSteps(conv resource.Conventions, owner types.NamespacedName, hashKey string) func(f *idiomtest.Fixture) []state.NewStep {
	return func(f *idiomtest.Fixture) []state.NewStep {
		svc := f.NewResource[*corev1.Service, *applycorev1.ServiceApplyConfiguration](
			conv, testGVR,
			func(nn types.NamespacedName) *applycorev1.ServiceApplyConfiguration {
				return applycorev1.Service(nn.Name, nn.Namespace)
			},
		)
		m := component.NewManaged(svc, ctxOwner, hashKey,
			func(_ context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
				return applycorev1.Service("managed", owner.Namespace).
					WithAnnotations(map[string]string{conv.OwnerAnnotationKey(owner): "owned"}).
					WithLabels(conv.ManagedLabels()).
					WithSpec(applycorev1.ServiceSpec().WithType(corev1.ServiceTypeClusterIP)), nil
			})
		return []state.NewStep{
			state.Do(func(ctx context.Context) context.Context { return ctxOwner.Set(ctx, owner) }),
			m.Ensure(),
			queue.Done,
		}
	}
}

// corruptHashOp overwrites the managed Service's hash annotation, simulating
// an external actor scribbling on a field Managed treats as its own --
// Ensure should detect the mismatch and self-heal on the next reconcile.
func corruptHashOp(owner types.NamespacedName, hashKey string) func(t T, f *idiomtest.Fixture) {
	return func(t T, f *idiomtest.Fixture) {
		patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:"corrupted"}}}`, hashKey))
		_, err := f.Client().Resource(testGVR).Namespace(owner.Namespace).
			Patch(context.Background(), "managed", types.MergePatchType, patch, metav1.PatchOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			require.NoError(t, err)
		}
	}
}

// deleteManagedOp deletes the managed Service out from under the pipeline --
// Ensure should recreate it on the next reconcile.
func deleteManagedOp(owner types.NamespacedName) func(t T, f *idiomtest.Fixture) {
	return func(t T, f *idiomtest.Fixture) {
		err := f.Client().Resource(testGVR).Namespace(owner.Namespace).
			Delete(context.Background(), "managed", metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			require.NoError(t, err)
		}
	}
}

func noopOp(_ T, _ *idiomtest.Fixture) {}

// TestRapidTDraws pins the adapter's draw contract: IntRange stays inside its
// inclusive bounds, including the degenerate lo == hi range. It asserts nothing
// about the distribution, which belongs to the engine.
func TestRapidTDraws(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		var d T = rapidT{rt}
		if v := d.IntRange(3, 4); v < 3 || v > 4 {
			d.Fatalf("IntRange(3, 4) drew %d", v)
		}
		if v := d.IntRange(7, 7); v != 7 {
			d.Fatalf("IntRange(7, 7) drew %d", v)
		}
		_ = d.Bool()
	})
}

// TestCheckHappyPath model-checks a real Managed.Ensure pipeline: rapid
// interleaves external drift (corrupting the hash annotation), deletion,
// and no-ops with reconciles, and every builtin invariant must hold across
// every run.
func TestCheckHappyPath(t *testing.T) {
	conv := testConventions()
	owner := testOwner()
	const hashKey = "modeltest/hash"

	Check(t, Config{
		NewFixture: func(t testing.TB) *idiomtest.Fixture {
			return idiomtest.New(t, idiomtest.WithScheme(testScheme(t)))
		},
		Steps: happyPathSteps(conv, owner, hashKey),
		Operations: map[string]func(t T, f *idiomtest.Fixture){
			"corrupt-hash":   corruptHashOp(owner, hashKey),
			"delete-managed": deleteManagedOp(owner),
			"noop":           noopOp,
		},
	})
}

// TestConvergenceDetectsNonConverging unit-tests Convergence directly
// against a pipeline that always requeues and never performs a zero-write
// Done pass -- it must never converge.
func TestConvergenceDetectsNonConverging(t *testing.T) {
	f := idiomtest.New(t)
	steps := []state.NewStep{queue.Requeue}
	registerPipeline(f, steps)
	defer unregisterPipeline(f)

	err := convergence(3).Check(f)
	require.Error(t, err)
}

// TestConvergenceRejectsRequeueAfterByDefault: a zero-write pass that ends in
// RequeueAfter is not converged unless the caller opts in.
func TestConvergenceRejectsRequeueAfterByDefault(t *testing.T) {
	f := idiomtest.New(t)
	registerPipeline(f, []state.NewStep{queue.RequeueAfter(time.Minute)})
	defer unregisterPipeline(f)

	err := convergence(3).Check(f)
	require.ErrorContains(t, err, "did not reach a zero-write Done pass")
}

// TestConvergenceAllowRequeueAfter: with AllowRequeueAfter, a zero-write pass
// that ends in exactly one RequeueAfter is converged, standalone and via Check.
func TestConvergenceAllowRequeueAfter(t *testing.T) {
	f := idiomtest.New(t)
	registerPipeline(f, []state.NewStep{queue.RequeueAfter(time.Minute)})
	defer unregisterPipeline(f)
	require.NoError(t, convergence(3, allowRequeueAfter()).Check(f))

	Check(t, Config{
		NewFixture:        func(t testing.TB) *idiomtest.Fixture { return idiomtest.New(t) },
		Steps:             func(*idiomtest.Fixture) []state.NewStep { return []state.NewStep{queue.RequeueAfter(time.Minute)} },
		Operations:        map[string]func(T, *idiomtest.Fixture){"noop": noopOp},
		AllowRequeueAfter: true,
	})
}

// TestAllowRequeueAfterStillRejectsRequeueErr: the option admits timer
// requeues only, never error requeues.
func TestAllowRequeueAfterStillRejectsRequeueErr(t *testing.T) {
	f := idiomtest.New(t)
	registerPipeline(f, []state.NewStep{queue.RequeueErr(fmt.Errorf("boom"))})
	defer unregisterPipeline(f)

	require.Error(t, convergence(3, allowRequeueAfter()).Check(f))
}

// TestIdempotencyDetectsNonIdempotent unit-tests Idempotency directly
// against a Managed pipeline whose Build embeds a per-call counter, making
// every built object's hash different from the last -- every pass applies,
// so Idempotency's one extra reconcile must observe a write and error.
func TestIdempotencyDetectsNonIdempotent(t *testing.T) {
	conv := testConventions()
	owner := testOwner()
	f := idiomtest.New(t)

	svc := f.NewResource[*corev1.Service, *applycorev1.ServiceApplyConfiguration](
		conv, testGVR,
		func(nn types.NamespacedName) *applycorev1.ServiceApplyConfiguration {
			return applycorev1.Service(nn.Name, nn.Namespace)
		},
	)

	var calls atomic.Int64
	m := component.NewManaged(svc, ctxOwner, "modeltest/hash",
		func(_ context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
			n := calls.Add(1)
			return applycorev1.Service("managed", owner.Namespace).
				WithAnnotations(map[string]string{
					conv.OwnerAnnotationKey(owner): "owned",
					// A build that isn't a pure function of desired state --
					// each call produces a different object, so the hash
					// annotation Ensure compares against never matches.
					"modeltest/build-counter": fmt.Sprintf("%d", n),
				}).
				WithLabels(conv.ManagedLabels()), nil
		})
	steps := []state.NewStep{
		state.Do(func(ctx context.Context) context.Context { return ctxOwner.Set(ctx, owner) }),
		m.Ensure(),
		queue.Done,
	}
	registerPipeline(f, steps)
	defer unregisterPipeline(f)

	err := idempotency().Check(f)
	require.Error(t, err)
}

// TestCacheImmutabilityDetectsMutation unit-tests CacheImmutability
// directly against a step that fetches an object from the cache and calls
// a setter on it without deep-copying first -- exactly the bug Cache.Get
// and Cache.List's sharing contract warns against.
func TestCacheImmutabilityDetectsMutation(t *testing.T) {
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cached",
			Namespace: "test",
			Labels:    map[string]string{"k": "v"},
		},
	}
	f := idiomtest.New(t, idiomtest.WithObjects(existing))
	cache := f.Cache[*corev1.Service](testGVR)

	steps := []state.NewStep{
		state.Do(func(ctx context.Context) context.Context {
			if obj, ok := cache.Get("test", "cached"); ok {
				// BUG: mutates the object the informer's store holds
				// directly, instead of deep-copying before writing.
				obj.SetLabels(map[string]string{"k": "mutated"})
			}
			return ctx
		}),
		queue.Done,
	}
	registerPipeline(f, steps)
	defer unregisterPipeline(f)

	err := cacheImmutability().Check(f)
	require.Error(t, err)
}

// captureTB records failures and logs; FailNow doesn't stop since rapid calls it last.
type captureTB struct {
	testing.TB

	mu     sync.Mutex
	failed bool
	logs   strings.Builder
}

func (c *captureTB) Log(args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintln(&c.logs, args...)
}

func (c *captureTB) Logf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(&c.logs, format+"\n", args...)
}

func (c *captureTB) Fail() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failed = true
}

func (c *captureTB) Failed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

func (c *captureTB) FailNow()                          { c.Fail() }
func (c *captureTB) Error(args ...any)                 { c.Log(args...); c.Fail() }
func (c *captureTB) Errorf(format string, args ...any) { c.Logf(format, args...); c.Fail() }
func (c *captureTB) Fatal(args ...any)                 { c.Log(args...); c.Fail() }
func (c *captureTB) Fatalf(format string, args ...any) { c.Logf(format, args...); c.Fail() }

func (c *captureTB) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logs.String()
}

// setFlag sets a rapid flag for the duration of t.
func setFlag(t *testing.T, name, value string) {
	t.Helper()
	prev := flag.Lookup(name).Value.String()
	require.NoError(t, flag.Set(name, value))
	t.Cleanup(func() { _ = flag.Set(name, prev) })
}

// runCaptured runs check against a captureTB, without writing a failfile.
func runCaptured(t *testing.T, cfg Config) *captureTB {
	t.Helper()
	setFlag(t, "rapid.nofailfile", "true")

	c := &captureTB{TB: t}
	check(c, cfg)
	return c
}

// TestCheckSmokeCounterexample: an always-requeuing pipeline never converges.
func TestCheckSmokeCounterexample(t *testing.T) {
	c := runCaptured(t, Config{
		NewFixture: func(t testing.TB) *idiomtest.Fixture { return idiomtest.New(t) },
		Steps: func(*idiomtest.Fixture) []state.NewStep {
			return []state.NewStep{queue.Requeue}
		},
		Operations: map[string]func(t T, f *idiomtest.Fixture){
			"noop": noopOp,
		},
		MaxReconcilesToConverge: 2,
	})
	require.True(t, c.Failed())
	require.Contains(t, c.output(), "Convergence")
}

var configMapGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

// twoPassSteps creates configmap "a" on pass one and "b" on pass two.
func twoPassSteps(f *idiomtest.Fixture) []state.NewStep {
	return []state.NewStep{
		state.Do(func(ctx context.Context) context.Context {
			cms := f.Client().Resource(configMapGVR).Namespace("test")
			for _, name := range []string{"a", "b"} {
				_, err := cms.Get(ctx, name, metav1.GetOptions{})
				if !apierrors.IsNotFound(err) {
					continue
				}
				u := &unstructured.Unstructured{}
				u.SetAPIVersion("v1")
				u.SetKind("ConfigMap")
				u.SetNamespace("test")
				u.SetName(name)
				_, _ = cms.Create(ctx, u, metav1.CreateOptions{})
				return ctx
			}
			return ctx
		}),
		queue.Done,
	}
}

func observeHalfDoneOp(observed *atomic.Bool) func(t T, f *idiomtest.Fixture) {
	return func(t T, f *idiomtest.Fixture) {
		list, err := f.Client().Resource(configMapGVR).Namespace("test").List(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		if len(list.Items) == 1 {
			observed.Store(true)
		}
	}
}

// ~1 run in 8 draws "reconcile" then "observe"; 100 checks make a miss negligible.
func TestInterleaveLetsOperationsSeeUnsettledState(t *testing.T) {
	setFlag(t, "rapid.checks", "100")
	for _, tc := range []struct {
		interleave bool
		want       bool
	}{
		{interleave: false, want: false},
		{interleave: true, want: true},
	} {
		t.Run(fmt.Sprintf("interleave=%v", tc.interleave), func(t *testing.T) {
			var observed atomic.Bool
			Check(t, Config{
				NewFixture: func(t testing.TB) *idiomtest.Fixture { return idiomtest.New(t) },
				Steps:      twoPassSteps,
				Operations: map[string]func(t T, f *idiomtest.Fixture){
					"observe": observeHalfDoneOp(&observed),
				},
				Interleave: tc.interleave,
			})
			require.Equal(t, tc.want, observed.Load())
		})
	}
}

// rapid.steps=0 draws empty sequences, so only the end-of-sequence check can fail.
func TestInterleaveChecksFinalState(t *testing.T) {
	setFlag(t, "rapid.steps", "0")

	c := runCaptured(t, Config{
		NewFixture: func(t testing.TB) *idiomtest.Fixture { return idiomtest.New(t) },
		Steps: func(*idiomtest.Fixture) []state.NewStep {
			return []state.NewStep{queue.Requeue}
		},
		Operations: map[string]func(t T, f *idiomtest.Fixture){
			"noop": noopOp,
		},
		MaxReconcilesToConverge: 2,
		Interleave:              true,
	})
	require.True(t, c.Failed())
	out := c.output()
	require.Contains(t, out, "Convergence")
	require.NotContains(t, out, `[rapid] draw action: "settle"`)
}

func TestInterleaveRejectsReservedOperationNames(t *testing.T) {
	c := runCaptured(t, Config{
		NewFixture: func(t testing.TB) *idiomtest.Fixture { return idiomtest.New(t) },
		Steps:      func(*idiomtest.Fixture) []state.NewStep { return []state.NewStep{queue.Done} },
		Operations: map[string]func(t T, f *idiomtest.Fixture){
			"settle": noopOp,
		},
		Interleave: true,
	})
	require.True(t, c.Failed())
	require.Contains(t, c.output(), `"settle"`)
}
