package adopt

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	kscheme "k8s.io/client-go/kubernetes/scheme"
	clientgotesting "k8s.io/client-go/testing"

	"github.com/authzed/ctxkey"

	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

var (
	stepsConfigMapGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

	// typedctx.WithDefault (DefaultingKey), not typedctx.NewKey (Key), is
	// used here deliberately: Key[V] is a zero-size struct{} regardless of
	// V, so two separately-allocated *Key[V] instances of the SAME V can
	// share an address (a documented Go zero-size-type property) and
	// silently collide as context keys. DefaultingKey carries a defaultValue
	// V field, giving each instance a distinct address.
	//
	// Owner and Adoptee are also left as typedctx keys deliberately, rather
	// than switched to ctxkey.New: Config.Owner and Config.Adoptee are
	// typedctx.MustValueContext[types.NamespacedName] readers, which typedctx keys
	// satisfy natively (MustValue), so this pins that compatibility path
	// end to end alongside the ctxkey-native Adopted writer below.
	ctxStepsOwner   = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
	ctxStepsAdoptee = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
	// Adopted is Config's writer field (ctxkey.ContextSet), so it uses
	// ctxkey.New directly -- the primary, non-adapted path. See
	// TestOwnAcceptsAdoptedViaTypedCtxAsCtxKey for the typedctx.AsCtxKey
	// adapter pin on this same field.
	ctxStepsAdopted = ctxkey.New[*corev1.ConfigMap]()
	// Separate Adoptee accessors for the two Config values composed in
	// TestContinueIfMissingDoesNotLeakAcrossComposedAdopts -- each Adopt in
	// that pipeline needs its own namespaced name live in ctx at the same
	// time.
	ctxStepsAdopteeA = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
	ctxStepsAdopteeB = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
)

func newStepsTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func newStepsConfigMapPatch(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
	return applycorev1.ConfigMap(nn.Name, nn.Namespace)
}

func waitForStepsSync(t *testing.T, h interface{ WaitForSync(context.Context) bool }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, h.WaitForSync(ctx), "informer did not sync in time")
}

// newStepsResource builds a Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]
// over a fresh fake dynamic client with Resource.OwnerIndex() already
// installed on its Cache. seed, if non-nil, is called with a cache-less
// Resource over the SAME client before the watched Cache is constructed, so
// that any Apply calls it makes (and the field-manager ownership they
// establish) are reflected in the Cache's initial list — avoiding any need
// to wait for watch events to propagate.
func newStepsResource(
	t *testing.T,
	conv resource.Conventions,
	selector labels.Selector,
	seed func(seed *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]),
) (*resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration], dynamic.Interface, func()) {
	t.Helper()

	scheme := newStepsTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme)

	seedResource := resource.New[*corev1.ConfigMap](conv, nil, client, stepsConfigMapGVR, newStepsConfigMapPatch)
	if seed != nil {
		seed(seedResource)
	}

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	idx := seedResource.OwnerIndex()

	opts := []informers.Option{informers.WithIndex(idx)}
	if selector != nil {
		opts = append(opts, informers.WithSelector(selector))
	}
	cache := set.Watch[*corev1.ConfigMap](cluster, stepsConfigMapGVR, opts...)
	waitForStepsSync(t, cache)

	b := resource.New(conv, cache, client, stepsConfigMapGVR, newStepsConfigMapPatch)
	return b, client, cache.Close
}

// newStepsCtx wires owner, adoptee, and a fake queue.Interface into ctx,
// returning the fake so its call counts can be asserted.
func newStepsCtx(owner, adoptee types.NamespacedName) (context.Context, *queuefake.FakeInterface) {
	ctx := context.Background()
	ctx = ctxStepsOwner.WithValue(ctx, owner)
	ctx = ctxStepsAdoptee.WithValue(ctx, adoptee)
	ctrls := &queuefake.FakeInterface{}
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ctrls)
	return ctx, ctrls
}

func getConfigMap(t *testing.T, client dynamic.Interface, nn types.NamespacedName) *corev1.ConfigMap {
	t.Helper()
	u, err := client.Resource(stepsConfigMapGVR).Namespace(nn.Namespace).Get(context.Background(), nn.Name, metav1.GetOptions{})
	require.NoError(t, err)
	cm := &corev1.ConfigMap{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, cm))
	return cm
}

// TestVisibleTerminatesOnMissingByDefault verifies that Visible's default
// (no ContinueIfMissing) behavior on an Adoptee that cannot be found is to
// call the OnMissing hook and terminate the pipeline via Done, without
// running the next step.
func TestVisibleTerminatesOnMissingByDefault(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	b, _, closeCache := newStepsResource(t, conv, nil, nil)
	defer closeCache()

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "missing-cm"}

	missingCalls := 0
	var missingErr error
	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted).
		OnMissing(func(_ context.Context, err error) {
			missingCalls++
			missingErr = err
		})

	ctx, ctrls := newStepsCtx(owner, adoptee)

	nextCalled := false
	pipeline := state.Sequence(Visible(cfg), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.Equal(t, 1, missingCalls)
	require.True(t, apierrors.IsNotFound(missingErr), "expected NotFound, got %v", missingErr)
	require.False(t, nextCalled, "next step should not run when Visible terminates")
	require.Equal(t, 1, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
}

// TestContinueIfMissingSkipsOwnAndPrune verifies that Visible's
// ContinueIfMissing option, taken on a missing Adoptee, continues the
// pipeline (rather than terminating) while marking it so that Own and
// Prune — composed via Adopt — become no-ops: no annotation or label is
// ever applied for the never-confirmed Adoptee.
func TestContinueIfMissingSkipsOwnAndPrune(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	b, client, closeCache := newStepsResource(t, conv, nil, nil)
	defer closeCache()

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "missing-cm"}

	missingCalls := 0
	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted).
		OnMissing(func(_ context.Context, _ error) {
			missingCalls++
		})

	ctx, ctrls := newStepsCtx(owner, adoptee)

	nextCalled := false
	var adoptedSeen *corev1.ConfigMap
	pipeline := state.Sequence(Adopt(cfg, ContinueIfMissing()), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		adoptedSeen, _ = ctxStepsAdopted.Value(ctx)
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.Equal(t, 1, missingCalls)
	require.True(t, nextCalled, "pipeline should continue past adoption")
	require.Nil(t, adoptedSeen, "Own should not have run, so Adopted should never be set")
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())

	// Own would have created the object (via an annotate-apply) had it not
	// been skipped; confirm it never did.
	_, err := client.Resource(stepsConfigMapGVR).Namespace(adoptee.Namespace).Get(context.Background(), adoptee.Name, metav1.GetOptions{})
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err))
}

// TestVisibleMissingHookQueueOperationWins verifies that when the
// OnMissing hook itself performs a queue operation, Visible terminates
// with that operation alone instead of adding its own Done.
func TestVisibleMissingHookQueueOperationWins(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts []VisibleOption
	}{
		{name: "default"},
		{name: "continue if missing", opts: []VisibleOption{ContinueIfMissing()}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conv := resource.Conventions{
				FieldManager:          "test-controller",
				ManagedLabel:          "example.com/managed",
				OwnerAnnotationPrefix: "example.com/owned-by-",
			}
			b, _, closeCache := newStepsResource(t, conv, nil, nil)
			defer closeCache()

			owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
			adoptee := types.NamespacedName{Namespace: "ns", Name: "missing-cm"}

			cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted).
				OnMissing(func(ctx context.Context, err error) {
					queue.NewQueueOperationsCtx().RequeueErr(ctx, err)
				})

			ctx, ctrls := newStepsCtx(owner, adoptee)

			nextCalled := false
			pipeline := state.Sequence(Adopt(cfg, tt.opts...), state.Do(func(ctx context.Context) context.Context {
				nextCalled = true
				return ctx
			}))
			state.Run(ctx, pipeline)

			require.False(t, nextCalled, "the hook's queue operation must end the pipeline")
			require.Equal(t, 1, ctrls.RequeueErrCallCount())
			require.True(t, apierrors.IsNotFound(ctrls.RequeueErrArgsForCall(0)))
			require.Equal(t, 0, ctrls.DoneCallCount(), "Visible must not add Done after the hook's queue operation")
			require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
		})
	}
}

// TestOwnAnnotatesWithPerOwnerFieldManager verifies that Own, given an
// object that is already visible (managed-labelled) but not yet owned by
// Owner, applies the owner-specific annotation using
// Conventions().OwnerFieldManager(Owner) as the field manager, invokes
// the OnAdopted hook, and sets the adopted key to the result.
func TestOwnAnnotatesWithPerOwnerFieldManager(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "cm-1"}

	b, client, closeCache := newStepsResource(t, conv, nil, func(seed *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
		patch := seed.NewPatch(adoptee).WithLabels(conv.ManagedLabels())
		_, err := seed.Apply(context.Background(), adoptee, patch, conv.FieldManager, true)
		require.NoError(t, err)
	})
	defer closeCache()

	adoptedCalls := 0
	var adoptedObj *corev1.ConfigMap
	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted).
		OnAdopted(func(_ context.Context, obj *corev1.ConfigMap) {
			adoptedCalls++
			adoptedObj = obj
		})

	ctx, ctrls := newStepsCtx(owner, adoptee)

	var capturedAdopted *corev1.ConfigMap
	pipeline := state.Sequence(Own(cfg), state.Do(func(ctx context.Context) context.Context {
		capturedAdopted = ctxStepsAdopted.MustValue(ctx)
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	require.Equal(t, 1, adoptedCalls)
	require.NotNil(t, adoptedObj)
	require.Equal(t, "owned", adoptedObj.GetAnnotations()[conv.OwnerAnnotationKey(owner)])
	require.NotNil(t, capturedAdopted)
	require.Equal(t, adoptee.Name, capturedAdopted.GetName())

	live := getConfigMap(t, client, adoptee)
	require.Equal(t, "owned", live.GetAnnotations()[conv.OwnerAnnotationKey(owner)])

	found := false
	for _, mf := range live.GetManagedFields() {
		if mf.Manager == conv.OwnerFieldManager(owner) {
			found = true
		}
	}
	require.True(t, found, "expected owner field manager %q among managed fields %+v", conv.OwnerFieldManager(owner), live.GetManagedFields())
}

// TestPruneSingleOwnerClearsLabels verifies that Prune, given a departed
// object indexed under Owner but no longer matching Adoptee, removes
// Owner's ownership annotation and — since no other owner-prefixed
// annotation remains — also removes the managed labels.
func TestPruneSingleOwnerClearsLabels(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	departed := types.NamespacedName{Namespace: "ns", Name: "departed-cm"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "current-cm"}

	b, client, closeCache := newStepsResource(t, conv, nil, func(seed *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
		ctx := context.Background()
		_, err := seed.Apply(ctx, departed, seed.NewPatch(departed).WithLabels(conv.ManagedLabels()), conv.FieldManager, true)
		require.NoError(t, err)
		_, err = seed.Apply(ctx, departed, seed.NewPatch(departed).WithAnnotations(map[string]string{
			conv.OwnerAnnotationKey(owner): Owned,
		}), conv.OwnerFieldManager(owner), true)
		require.NoError(t, err)
	})
	defer closeCache()

	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted)

	ctx, ctrls := newStepsCtx(owner, adoptee)
	state.Run(ctx, Prune(cfg))

	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())

	live := getConfigMap(t, client, departed)
	require.NotContains(t, live.GetAnnotations(), conv.OwnerAnnotationKey(owner))
	require.NotContains(t, live.GetLabels(), conv.ManagedLabel)
}

// TestPruneIgnoresNonOwnedAnnotationValues verifies Prune's value
// contract: only owner-prefixed annotations whose value is Owned count as
// ownership. A prefixed annotation with any other value neither blocks
// managed-label cleanup nor gets removed itself.
func TestPruneIgnoresNonOwnedAnnotationValues(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	departed := types.NamespacedName{Namespace: "ns", Name: "departed-cm"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "current-cm"}
	junkKey := conv.OwnerAnnotationPrefix + "junk-owner"

	b, client, closeCache := newStepsResource(t, conv, nil, func(seed *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
		ctx := context.Background()
		_, err := seed.Apply(ctx, departed, seed.NewPatch(departed).WithLabels(conv.ManagedLabels()), conv.FieldManager, true)
		require.NoError(t, err)
		_, err = seed.Apply(ctx, departed, seed.NewPatch(departed).WithAnnotations(map[string]string{
			conv.OwnerAnnotationKey(owner): Owned,
		}), conv.OwnerFieldManager(owner), true)
		require.NoError(t, err)
		_, err = seed.Apply(ctx, departed, seed.NewPatch(departed).WithAnnotations(map[string]string{
			junkKey: "not-owned",
		}), "some-other-writer", true)
		require.NoError(t, err)
	})
	defer closeCache()

	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted)

	ctx, ctrls := newStepsCtx(owner, adoptee)
	state.Run(ctx, Prune(cfg))

	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())

	live := getConfigMap(t, client, departed)
	require.NotContains(t, live.GetAnnotations(), conv.OwnerAnnotationKey(owner))
	require.NotContains(t, live.GetLabels(), conv.ManagedLabel,
		"a non-Owned annotation value must not block managed-label cleanup")
	require.Equal(t, "not-owned", live.GetAnnotations()[junkKey],
		"a non-Owned annotation must be left untouched")
}

// TestPruneTwoOwnersKeepsLabels verifies that Prune, given a departed
// object owned by two owners, removes only the processed owner's
// annotation and leaves the managed labels in place because the other
// owner's annotation still remains.
func TestPruneTwoOwnersKeepsLabels(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner1 := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	owner2 := types.NamespacedName{Namespace: "ns", Name: "owner-2"}
	departed := types.NamespacedName{Namespace: "ns", Name: "departed-cm"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "current-cm"}

	b, client, closeCache := newStepsResource(t, conv, nil, func(seed *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
		ctx := context.Background()
		_, err := seed.Apply(ctx, departed, seed.NewPatch(departed).WithLabels(conv.ManagedLabels()), conv.FieldManager, true)
		require.NoError(t, err)
		_, err = seed.Apply(ctx, departed, seed.NewPatch(departed).WithAnnotations(map[string]string{
			conv.OwnerAnnotationKey(owner1): Owned,
		}), conv.OwnerFieldManager(owner1), true)
		require.NoError(t, err)
		_, err = seed.Apply(ctx, departed, seed.NewPatch(departed).WithAnnotations(map[string]string{
			conv.OwnerAnnotationKey(owner2): Owned,
		}), conv.OwnerFieldManager(owner2), true)
		require.NoError(t, err)
	})
	defer closeCache()

	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted)

	// Prune only owner1's ownership; owner2's should remain untouched.
	ctx, ctrls := newStepsCtx(owner1, adoptee)
	state.Run(ctx, Prune(cfg))

	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())

	live := getConfigMap(t, client, departed)
	require.NotContains(t, live.GetAnnotations(), conv.OwnerAnnotationKey(owner1))
	require.Equal(t, "owned", live.GetAnnotations()[conv.OwnerAnnotationKey(owner2)])
	require.Equal(t, conv.ManagedLabels()[conv.ManagedLabel], live.GetLabels()[conv.ManagedLabel],
		"labels must remain because owner2 still references the object")
}

// TestVisibleAppliesExtraLabels verifies that Visible applies
// Config.WithExtraLabels for the owner alongside the managed labels, and treats
// a cached object lacking any of them as not yet visible.
func TestNewPanicsOnNilArgument(t *testing.T) {
	b, _, closeCache := newStepsResource(t, resource.Conventions{ManagedLabel: "example.com/managed"}, nil, nil)
	defer closeCache()

	require.PanicsWithValue(t, "adopt.New: nil Resource", func() {
		New[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration](nil, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted)
	})
	require.PanicsWithValue(t, "adopt.New: nil owner", func() {
		New(b, nil, ctxStepsAdoptee, ctxStepsAdopted)
	})
	require.PanicsWithValue(t, "adopt.New: nil adoptee", func() {
		New(b, ctxStepsOwner, nil, ctxStepsAdopted)
	})
	require.PanicsWithValue(t, "adopt.New: nil adopted", func() {
		New(b, ctxStepsOwner, ctxStepsAdoptee, nil)
	})
}

func TestVisibleAppliesExtraLabels(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "cm-1"}

	// Cached with the managed label but without the extra ones.
	b, client, closeCache := newStepsResource(t, conv, nil, func(seed *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
		_, err := seed.Apply(context.Background(), adoptee, seed.NewPatch(adoptee).WithLabels(conv.ManagedLabels()), conv.FieldManager, true)
		require.NoError(t, err)
	})
	defer closeCache()

	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted).
		WithExtraLabels(func(owner types.NamespacedName) map[string]string {
			return map[string]string{"example.com/component": "config", "example.com/owner": owner.Name}
		})
	ctx, ctrls := newStepsCtx(owner, adoptee)
	nextCalled := false
	state.Run(ctx, state.Sequence(Visible(cfg), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	})))

	require.True(t, nextCalled)
	require.Zero(t, ctrls.RequeueAPIErrCallCount())
	live := getConfigMap(t, client, adoptee)
	require.Equal(t, map[string]string{
		"example.com/managed":   "true",
		"example.com/component": "config",
		"example.com/owner":     "owner-1",
	}, live.GetLabels())
}

// TestOwnClaimsIndexedButUnclaimedAdoptee verifies that an owner index
// listing Adoptee is not taken as Owner's claim: an index that also keys on
// a label (here, one Visible applies) lists Adoptee before it is claimed, and
// Own must still annotate it.
func TestOwnClaimsIndexedButUnclaimedAdoptee(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "cm-1"}
	byOwnerLabel := informers.Index[*corev1.ConfigMap]{
		Name: "by-owner-label",
		Fn: func(cm *corev1.ConfigMap) []string {
			if name, ok := cm.GetLabels()["example.com/owner"]; ok {
				return []string{types.NamespacedName{Namespace: cm.GetNamespace(), Name: name}.String()}
			}
			return nil
		},
	}

	client := clientfake.NewFakeDynamicClient(newStepsTestScheme(t))
	seed := resource.New[*corev1.ConfigMap](conv, nil, client, stepsConfigMapGVR, newStepsConfigMapPatch)
	_, err := seed.Apply(context.Background(), adoptee, seed.NewPatch(adoptee).WithLabels(map[string]string{"example.com/owner": owner.Name}), "someone", true)
	require.NoError(t, err)
	set := informers.NewSet()
	defer set.Close()
	cache := set.Watch[*corev1.ConfigMap](informers.NewCluster(client), stepsConfigMapGVR, informers.WithIndex(byOwnerLabel))
	waitForStepsSync(t, cache)
	b := resource.New(conv, cache, client, stepsConfigMapGVR, newStepsConfigMapPatch).WithOwnerIndex(byOwnerLabel)

	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted)
	ctx, ctrls := newStepsCtx(owner, adoptee)
	adopted := 0
	cfg.OnAdopted(func(context.Context, *corev1.ConfigMap) { adopted++ })
	state.Run(ctx, Own(cfg))

	require.Zero(t, ctrls.RequeueAPIErrCallCount()+ctrls.RequeueErrCallCount())
	require.Equal(t, 1, adopted)
	live := getConfigMap(t, client, adoptee)
	require.Equal(t, Owned, live.GetAnnotations()[conv.OwnerAnnotationKey(owner)])
}

// TestPruneOtherOwnerPrefixKeepsLabels verifies that with
// Config.WithOtherOwnerPrefix set, an Owned annotation under that broader prefix
// counts as another owner's claim, so Prune keeps the managed labels.
func TestPruneOtherOwnerPrefixKeepsLabels(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owner.a/",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	departed := types.NamespacedName{Namespace: "ns", Name: "departed-cm"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "current-cm"}
	otherRoleKey := "example.com/owner.b/owner-2"

	b, client, closeCache := newStepsResource(t, conv, nil, func(seed *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
		ctx := context.Background()
		_, err := seed.Apply(ctx, departed, seed.NewPatch(departed).WithLabels(conv.ManagedLabels()), conv.FieldManager, true)
		require.NoError(t, err)
		_, err = seed.Apply(ctx, departed, seed.NewPatch(departed).WithAnnotations(map[string]string{
			conv.OwnerAnnotationKey(owner): Owned,
		}), conv.OwnerFieldManager(owner), true)
		require.NoError(t, err)
		_, err = seed.Apply(ctx, departed, seed.NewPatch(departed).WithAnnotations(map[string]string{
			otherRoleKey: Owned,
		}), "other-role", true)
		require.NoError(t, err)
	})
	defer closeCache()

	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted).
		WithOtherOwnerPrefix("example.com/owner")
	ctx, ctrls := newStepsCtx(owner, adoptee)
	state.Run(ctx, Prune(cfg))

	require.Zero(t, ctrls.RequeueAPIErrCallCount())
	live := getConfigMap(t, client, departed)
	require.NotContains(t, live.GetAnnotations(), conv.OwnerAnnotationKey(owner))
	require.Equal(t, Owned, live.GetAnnotations()[otherRoleKey])
	require.Equal(t, "true", live.GetLabels()[conv.ManagedLabel],
		"labels must remain while another role still claims the object")
}

// TestAdoptEndToEnd exercises the full Adopt recipe against the fake
// client: an existing-but-unmanaged object becomes visible (labelled) and
// owned (annotated) in a single pipeline run.
func TestAdoptEndToEnd(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "cm-1"}

	// The Cache is scoped to the managed-label selector, mirroring a
	// controller's real label-filtered watch: an object that exists in the
	// cluster but isn't yet labelled is invisible to the cache, forcing
	// Visible's live Exists path.
	selector := labels.SelectorFromSet(conv.ManagedLabels())

	scheme := newStepsTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, &corev1.ConfigMap{
		Namespace: adoptee.Namespace, Name: adoptee.Name,
	})

	seedResource := resource.New[*corev1.ConfigMap](conv, nil, client, stepsConfigMapGVR, newStepsConfigMapPatch)
	idx := seedResource.OwnerIndex()

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	cache := set.Watch[*corev1.ConfigMap](cluster, stepsConfigMapGVR, informers.WithIndex(idx), informers.WithSelector(selector))
	defer cache.Close()
	waitForStepsSync(t, cache)

	b := resource.New(conv, cache, client, stepsConfigMapGVR, newStepsConfigMapPatch)

	missingCalls := 0
	adoptedCalls := 0
	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, ctxStepsAdopted).
		OnAdopted(func(_ context.Context, _ *corev1.ConfigMap) {
			adoptedCalls++
		}).
		OnMissing(func(_ context.Context, _ error) {
			missingCalls++
		})

	ctx, ctrls := newStepsCtx(owner, adoptee)

	nextCalled := false
	var capturedAdopted *corev1.ConfigMap
	pipeline := state.Sequence(Adopt(cfg), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		capturedAdopted = ctxStepsAdopted.MustValue(ctx)
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.Equal(t, 0, missingCalls)
	require.Equal(t, 1, adoptedCalls)
	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	require.NotNil(t, capturedAdopted)

	live := getConfigMap(t, client, adoptee)
	require.Equal(t, conv.ManagedLabels()[conv.ManagedLabel], live.GetLabels()[conv.ManagedLabel])
	require.Equal(t, "owned", live.GetAnnotations()[conv.OwnerAnnotationKey(owner)])
}

// TestContinueIfMissingDoesNotLeakAcrossComposedAdopts is a regression test
// for the ContinueIfMissing skip marker leaking across composed Adopts: a
// state.Sequence(adopt.Adopt(cfgA, adopt.ContinueIfMissing()),
// adopt.Adopt(cfgB)) where cfgA's Adoptee is missing must not suppress
// cfgB's Own and Prune -- cfgB's Adoptee must still end up fully adopted
// (managed label from Visible, owner annotation from Own).
func TestContinueIfMissingDoesNotLeakAcrossComposedAdopts(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	missingAdoptee := types.NamespacedName{Namespace: "ns", Name: "missing-cm"}
	presentAdoptee := types.NamespacedName{Namespace: "ns", Name: "present-cm"}

	// The Cache is scoped to the managed-label selector, mirroring
	// TestAdoptEndToEnd: presentAdoptee exists in the cluster but isn't yet
	// labelled, so it's invisible to the cache and forces Visible's live
	// Exists path for both cfgA and cfgB.
	selector := labels.SelectorFromSet(conv.ManagedLabels())

	scheme := newStepsTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, &corev1.ConfigMap{
		Namespace: presentAdoptee.Namespace, Name: presentAdoptee.Name,
	})

	seedResource := resource.New[*corev1.ConfigMap](conv, nil, client, stepsConfigMapGVR, newStepsConfigMapPatch)
	idx := seedResource.OwnerIndex()

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	cache := set.Watch[*corev1.ConfigMap](cluster, stepsConfigMapGVR, informers.WithIndex(idx), informers.WithSelector(selector))
	defer cache.Close()
	waitForStepsSync(t, cache)

	b := resource.New(conv, cache, client, stepsConfigMapGVR, newStepsConfigMapPatch)

	cfgA := New(b, ctxStepsOwner, ctxStepsAdopteeA, ctxStepsAdopted)
	cfgB := New(b, ctxStepsOwner, ctxStepsAdopteeB, ctxStepsAdopted)

	ctx := context.Background()
	ctx = ctxStepsOwner.WithValue(ctx, owner)
	ctx = ctxStepsAdopteeA.WithValue(ctx, missingAdoptee)
	ctx = ctxStepsAdopteeB.WithValue(ctx, presentAdoptee)
	ctrls := &queuefake.FakeInterface{}
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ctrls)

	nextCalled := false
	pipeline := state.Sequence(
		Adopt(cfgA, ContinueIfMissing()),
		Adopt(cfgB),
		state.Do(func(ctx context.Context) context.Context {
			nextCalled = true
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.True(t, nextCalled, "pipeline should continue past both Adopts")
	require.Equal(t, 0, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())

	// cfgA's adoptee was never created -- Visible's missing-path took
	// ContinueIfMissing, and Own never runs for a never-confirmed Adoptee.
	_, err := client.Resource(stepsConfigMapGVR).Namespace(missingAdoptee.Namespace).Get(context.Background(), missingAdoptee.Name, metav1.GetOptions{})
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err))

	// cfgB's adoptee must be fully adopted -- both the managed label (from
	// Visible) and the owner annotation (from Own) -- proving cfgA's
	// ContinueIfMissing skip didn't leak into cfgB's Own and Prune.
	live := getConfigMap(t, client, presentAdoptee)
	require.Equal(t, conv.ManagedLabels()[conv.ManagedLabel], live.GetLabels()[conv.ManagedLabel])
	require.Equal(t, "owned", live.GetAnnotations()[conv.OwnerAnnotationKey(owner)])
}

// TestOwnAcceptsAdoptedViaTypedCtxAsCtxKey verifies that Config.Adopted, in
// addition to a native ctxkey.Key (the primary path used by ctxStepsAdopted
// elsewhere in this file), also accepts a typedctx key wrapped with
// typedctx.AsCtxKey -- pinning the adapter path end to end for existing
// typedctx-based controllers that haven't migrated their writer keys.
func TestOwnAcceptsAdoptedViaTypedCtxAsCtxKey(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "cm-1"}

	b, _, closeCache := newStepsResource(t, conv, nil, func(seed *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
		patch := seed.NewPatch(adoptee).WithLabels(conv.ManagedLabels())
		_, err := seed.Apply(context.Background(), adoptee, patch, conv.FieldManager, true)
		require.NoError(t, err)
	})
	defer closeCache()

	adoptedKey := typedctx.AsCtxKey[*corev1.ConfigMap](typedctx.WithDefault[*corev1.ConfigMap](nil))
	cfg := New(b, ctxStepsOwner, ctxStepsAdoptee, adoptedKey)

	ctx, ctrls := newStepsCtx(owner, adoptee)

	var captured *corev1.ConfigMap
	pipeline := state.Sequence(Own(cfg), state.Do(func(ctx context.Context) context.Context {
		captured = adoptedKey.MustValue(ctx)
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	require.NotNil(t, captured)
	require.Equal(t, adoptee.Name, captured.GetName())
}

func TestVisibleReappliesMissingScopeLabel(t *testing.T) {
	const scope = "example.com/credential-scope"
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
		OwnerScopeLabel:       scope,
	}
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "creds", Labels: map[string]string{"example.com/managed": "true"}},
	}
	client := clientfake.NewFakeDynamicClient(kscheme.Scheme, secret)
	secrets := newSecretResource(t, conv, client)

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "creds"}
	ctxAdopted := ctxkey.New[*corev1.Secret]()
	cfg := New(secrets, ctxStepsOwner, ctxStepsAdoptee, ctxAdopted)

	ctx, ctrls := newStepsCtx(owner, adoptee)
	state.Run(ctx, state.Sequence(Visible(cfg), queue.Done))
	require.Equal(t, 1, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())

	u, err := client.Resource(corev1.SchemeGroupVersion.WithResource("secrets")).Namespace("ns").Get(context.Background(), "creds", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "true", u.GetLabels()[scope])
	require.Equal(t, "true", u.GetLabels()["example.com/managed"])

	var applies []clientgotesting.PatchAction
	for _, a := range client.(clientgotesting.FakeClient).Actions() {
		if pa, ok := a.(clientgotesting.PatchAction); ok && pa.GetPatchType() == types.ApplyPatchType {
			applies = append(applies, pa)
		}
	}
	require.Len(t, applies, 1, "want exactly one re-label apply")
	require.Equal(t, "creds", applies[0].GetName())
}

// newStaleCacheResource returns a Secret Resource whose informer cache holds
// seeded (with a UID), while its live client holds nothing: the state of an
// object deleted on the server before the cache has observed it. The
// returned live client records what a step does to the live store.
func newStaleCacheResource(t *testing.T, conv resource.Conventions, seeded *corev1.Secret, liveObjects ...runtime.Object) (*resource.Resource[*corev1.Secret, *applycorev1.SecretApplyConfiguration], dynamic.Interface) {
	t.Helper()
	cached := newSecretResource(t, conv, clientfake.NewFakeDynamicClient(kscheme.Scheme, seeded))
	live := clientfake.NewFakeDynamicClient(kscheme.Scheme, liveObjects...)
	return resource.New(conv, cached.Cache(), live, stepsSecretGVR, newStepsSecretPatch), live
}

var stepsSecretGVR = corev1.SchemeGroupVersion.WithResource("secrets")

func newStepsSecretPatch(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
	return applycorev1.Secret(nn.Name, nn.Namespace)
}

// newSecretResource builds a Secret Resource over client, with a synced
// Cache that has Resource.OwnerIndex() installed. The Cache is closed when
// the test ends.
func newSecretResource(t *testing.T, conv resource.Conventions, client dynamic.Interface) *resource.Resource[*corev1.Secret, *applycorev1.SecretApplyConfiguration] {
	t.Helper()
	idx := resource.New[*corev1.Secret](conv, nil, client, stepsSecretGVR, newStepsSecretPatch).OwnerIndex()
	cache := informers.NewSet().Watch[*corev1.Secret](informers.NewCluster(client), stepsSecretGVR, informers.WithIndex(idx))
	t.Cleanup(cache.Close)
	waitForStepsSync(t, cache)
	return resource.New(conv, cache, client, stepsSecretGVR, newStepsSecretPatch)
}

func requireSecretAbsent(t *testing.T, live dynamic.Interface, name string) {
	t.Helper()
	_, err := live.Resource(corev1.SchemeGroupVersion.WithResource("secrets")).Namespace("ns").Get(context.Background(), name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "a stale-cache apply must not create the object: %v", err)
}

func staleSecret(name string, annotations map[string]string, lbls map[string]string) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, UID: "uid-" + types.UID(name), Annotations: annotations, Labels: lbls},
	}
}

var staleConv = resource.Conventions{
	FieldManager:          "test-controller",
	ManagedLabel:          "example.com/managed",
	OwnerAnnotationPrefix: "example.com/owned-by-",
	OwnerScopeLabel:       "example.com/credential-scope",
}

// TestVisibleStaleCacheDeletedObjectIsMissing verifies that re-labelling a
// cached object that was deleted live takes the missing path instead of
// recreating it as a label-only object: the cached UID makes the apply fail.
func TestVisibleStaleCacheDeletedObjectIsMissing(t *testing.T) {
	secrets, live := newStaleCacheResource(t, staleConv, staleSecret("creds", nil, map[string]string{"example.com/managed": "true"}))

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "creds"}
	missingCalls := 0
	cfg := New(secrets, ctxStepsOwner, ctxStepsAdoptee, ctxkey.New[*corev1.Secret]()).
		OnMissing(func(_ context.Context, err error) {
			require.True(t, apierrors.IsConflict(err), "got %v", err)
			missingCalls++
		})

	ctx, ctrls := newStepsCtx(owner, adoptee)
	nextCalled := false
	state.Run(ctx, state.Sequence(Visible(cfg), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	})))

	require.Equal(t, 1, missingCalls)
	require.False(t, nextCalled)
	require.Equal(t, 1, ctrls.DoneCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	requireSecretAbsent(t, live, "creds")
}

func TestVisibleStaleCacheDeletedObjectContinueIfMissing(t *testing.T) {
	secrets, live := newStaleCacheResource(t, staleConv, staleSecret("creds", nil, map[string]string{"example.com/managed": "true"}))

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "creds"}
	cfg := New(secrets, ctxStepsOwner, ctxStepsAdoptee, ctxkey.New[*corev1.Secret]())
	ctx, ctrls := newStepsCtx(owner, adoptee)
	nextCalled := false
	state.Run(ctx, state.Sequence(Visible(cfg, ContinueIfMissing()), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	})))
	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	requireSecretAbsent(t, live, "creds")
}

// TestOwnStaleCacheDeletedObjectDoesNotRecreate verifies Own's annotation
// apply to a cache-read object that was deleted live fails (and is requeued
// like any apply error; the next reconcile sees the cache catch up and takes
// Visible's missing path) rather than creating an annotation-only object.
func TestOwnStaleCacheDeletedObjectDoesNotRecreate(t *testing.T) {
	secrets, live := newStaleCacheResource(t, staleConv, staleSecret("creds", nil, map[string]string{"example.com/managed": "true"}))

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "creds"}
	cfg := New(secrets, ctxStepsOwner, ctxStepsAdoptee, ctxkey.New[*corev1.Secret]())
	ctx, ctrls := newStepsCtx(owner, adoptee)
	state.Run(ctx, Own(cfg))

	require.Equal(t, 1, ctrls.RequeueAPIErrCallCount())
	requireSecretAbsent(t, live, "creds")
}

// TestPruneStaleCacheDeletedObjectDoesNotRecreate is the Prune analogue: the
// stale "extra" object must not be recreated by the annotation or label
// removal applies.
func TestPruneStaleCacheDeletedObjectDoesNotRecreate(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	annKey := staleConv.OwnerAnnotationKey(owner)
	secrets, live := newStaleCacheResource(t, staleConv, staleSecret("old",
		map[string]string{annKey: Owned}, map[string]string{"example.com/managed": "true", staleConv.OwnerScopeLabel: "true"}))

	adoptee := types.NamespacedName{Namespace: "ns", Name: "creds"}
	cfg := New(secrets, ctxStepsOwner, ctxStepsAdoptee, ctxkey.New[*corev1.Secret]())
	ctx, ctrls := newStepsCtx(owner, adoptee)
	state.Run(ctx, Prune(cfg))

	require.Equal(t, 1, ctrls.RequeueAPIErrCallCount())
	requireSecretAbsent(t, live, "old")
}

// TestVisibleReplacedObjectIsAPIError verifies that a cached object replaced
// live (same name, different UID) is not treated as missing: the API server
// answers 422 Invalid, so Visible requeues and the ObjectMissing hook is not
// called, and the replacement is left untouched.
func TestVisibleReplacedObjectIsAPIError(t *testing.T) {
	cachedSecret := staleSecret("creds", nil, map[string]string{"example.com/managed": "true"})
	replacement := staleSecret("creds", nil, nil)
	replacement.UID = "uid-replacement"
	secrets, live := newStaleCacheResource(t, staleConv, cachedSecret, replacement)

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "creds"}
	cfg := New(secrets, ctxStepsOwner, ctxStepsAdoptee, ctxkey.New[*corev1.Secret]()).
		OnMissing(func(context.Context, error) { t.Error("OnMissing must not be called for a replaced object") })
	ctx, ctrls := newStepsCtx(owner, adoptee)
	state.Run(ctx, Visible(cfg))

	require.Equal(t, 1, ctrls.RequeueAPIErrCallCount())
	require.Equal(t, 0, ctrls.DoneCallCount())
	u, err := live.Resource(corev1.SchemeGroupVersion.WithResource("secrets")).Namespace("ns").Get(context.Background(), "creds", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, types.UID("uid-replacement"), u.GetUID())
	require.Empty(t, u.GetLabels())
}
