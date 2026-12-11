package component

import (
	"context"
	"errors"
	maps0 "maps"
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
	clientgotesting "k8s.io/client-go/testing"

	"github.com/authzed/ctxkey"

	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/hash"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

var (
	managedServiceGVR = corev1.SchemeGroupVersion.WithResource("services")

	// typedctx.WithDefault (DefaultingKey), not typedctx.NewKey (Key), is used
	// here deliberately: Key[V] is a zero-size struct{} regardless of V, so
	// two separately allocated *Key[V] instances of the same V can collide as
	// context keys.
	//
	// ctxManagedOwner is left as a typedctx key deliberately, rather than
	// switched to ctxkey.New: Managed.Owner is a typedctx.MustValueContext,
	// which typedctx keys satisfy natively (MustValue), so this pins that
	// compatibility path.
	ctxManagedOwner = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
	// ctxManagedOwned is Load's writer parameter (ctxkey.ContextSet), so it
	// uses ctxkey.New directly -- ctxkey.Key has no comparability
	// requirement on V, unlike typedctx.DefaultingKey, so the
	// non-comparable []*corev1.Service poses no issue here.
	ctxManagedOwned = ctxkey.New[[]*corev1.Service]()
)

// reactorPrepender is satisfied by any dynamic.Interface backed by
// k8s.io/client-go/testing.Fake -- including clientfake's wrapper, whose
// embedding promotes Fake.PrependReactor even though the wrapper type
// itself is unexported. Asserting against this interface (rather than a
// concrete *dynamicfake.FakeDynamicClient) lets tests inject reactors
// without depending on clientfake's internal wrapper type.
type reactorPrepender interface {
	PrependReactor(verb, resource string, reaction clientgotesting.ReactionFunc)
}

func newManagedTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func newManagedServicePatch(nn types.NamespacedName) *applycorev1.ServiceApplyConfiguration {
	return applycorev1.Service(nn.Name, nn.Namespace)
}

func waitForManagedSync(t *testing.T, h interface{ WaitForSync(context.Context) bool }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, h.WaitForSync(ctx), "informer did not sync in time")
}

// newManagedResource builds a Resource[*corev1.Service, *applycorev1.ServiceApplyConfiguration]
// over a fresh fake dynamic client, seeded with existing, with Resource.OwnerIndex()
// installed on its Cache and its Cache scoped to the managed-label selector
// (matching a real controller's filtered watch).
func newManagedResource(
	t *testing.T,
	conv resource.Conventions,
	existing ...runtime.Object,
) (*resource.Resource[*corev1.Service, *applycorev1.ServiceApplyConfiguration], dynamic.Interface, func()) {
	t.Helper()

	scheme := newManagedTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, existing...)

	seedResource := resource.New[*corev1.Service](conv, nil, client, managedServiceGVR, newManagedServicePatch)
	idx := seedResource.OwnerIndex()

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	cache := set.Watch[*corev1.Service](cluster, managedServiceGVR, informers.WithIndex(idx))
	waitForManagedSync(t, cache)

	b := resource.New(conv, cache, client, managedServiceGVR, newManagedServicePatch)
	return b, client, cache.Close
}

// newManagedResourceNoIndex builds a Resource like newManagedResource, except
// its Cache is built without Resource.OwnerIndex() installed -- simulating
// a caller that forgot informers.WithIndex(Resource.OwnerIndex()) when
// building the watch. Every ByOwnerIndex call against the result (and so
// every list, Load, Ensure, or Teardown call) returns an error.
func newManagedResourceNoIndex(
	t *testing.T,
	conv resource.Conventions,
	existing ...runtime.Object,
) (*resource.Resource[*corev1.Service, *applycorev1.ServiceApplyConfiguration], dynamic.Interface, func()) {
	t.Helper()

	scheme := newManagedTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, existing...)

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	cache := set.Watch[*corev1.Service](cluster, managedServiceGVR)
	waitForManagedSync(t, cache)

	b := resource.New(conv, cache, client, managedServiceGVR, newManagedServicePatch)
	return b, client, cache.Close
}

// newManagedCtx wires owner and a fake queue.Interface into ctx, returning
// the fake so its call counts can be asserted.
func newManagedCtx(owner types.NamespacedName) (context.Context, *queuefake.FakeInterface) {
	ctx := context.Background()
	ctx = ctxManagedOwner.WithValue(ctx, owner)
	ctrls := &queuefake.FakeInterface{}
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ctrls)
	return ctx, ctrls
}

func getManagedService(t *testing.T, client dynamic.Interface, nn types.NamespacedName) *corev1.Service {
	t.Helper()
	u, err := client.Resource(managedServiceGVR).Namespace(nn.Namespace).Get(context.Background(), nn.Name, metav1.GetOptions{})
	require.NoError(t, err)
	svc := &corev1.Service{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, svc))
	return svc
}

// ownedServicesByOwner injects the reverse-index annotation that ties an
// object to owner, mirroring what a controller's own apply would have written
// earlier in a real pipeline.
func ownerAnnotation(conv resource.Conventions, owner types.NamespacedName) map[string]string {
	return map[string]string{conv.OwnerAnnotationKey(owner): "owned"}
}

const managedComponentLabel = "example.com/component"

func newManagedComponentSelector(_ context.Context) labels.Selector {
	return labels.SelectorFromSet(map[string]string{managedComponentLabel: "the-main-service-component"})
}

func newManagedBuild(owner types.NamespacedName) func(context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
	return func(_ context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
		return applycorev1.Service("test", owner.Namespace).
			WithLabels(map[string]string{managedComponentLabel: "the-main-service-component"}).
			WithSpec(applycorev1.ServiceSpec().WithType(corev1.ServiceTypeClusterIP)), nil
	}
}

// TestEnsureCreatesWhenAbsent verifies that Ensure applies the built object
// when no owned object carries a matching hash annotation -- including when
// there are zero owned objects at all.
func TestEnsureCreatesWhenAbsent(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, client, closeCache := newManagedResource(t, conv)
	defer closeCache()

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash", newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.True(t, nextCalled, "Ensure should continue the pipeline")
	require.Equal(t, 0, ctrls.RequeueErrCallCount())

	live := getManagedService(t, client, types.NamespacedName{Namespace: "test", Name: "test"})
	require.Equal(t, "the-main-service-component", live.GetLabels()[managedComponentLabel])
	require.NotEmpty(t, live.GetAnnotations()["example.com/component-hash"])
}

// TestEnsureNoOpsWhenHashMatches verifies that Ensure does nothing -- no
// apply -- when an owned object already carries the exact hash annotation
// the built object would compute.
func TestEnsureNoOpsWhenHashMatches(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	hashKey := "example.com/component-hash"

	built, err := newManagedBuild(owner)(context.Background())
	require.NoError(t, err)
	hasher := hash.NewObjectHash()
	wantHash := hasher.Hash(built)

	existing := &corev1.Service{
		Name:      "test",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: mergeMaps(ownerAnnotation(conv, owner), map[string]string{hashKey: wantHash}),
	}

	b, client, closeCache := newManagedResource(t, conv, existing)
	defer closeCache()

	m := NewManaged(b, ctxManagedOwner, hashKey, newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())

	live := getManagedService(t, client, types.NamespacedName{Namespace: "test", Name: "test"})
	// The object's resourceVersion is unchanged since no apply was issued.
	// Confirm the hash annotation is still exactly what we seeded -- an
	// apply would have overwritten it with an identical value, so this
	// doesn't distinguish. What matters here is that no write occurred at
	// all, which we approximate by checking no other services exist.
	require.Equal(t, wantHash, live.GetAnnotations()[hashKey])

	list, err := client.Resource(managedServiceGVR).Namespace("test").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1, "no extra object should have been created")
}

func mergeMaps(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		maps0.Copy(out, m)
	}
	return out
}

// TestEnsureDeletesExtrasWhenOneMatches verifies that Ensure deletes owned
// objects that don't carry the matching hash annotation, but only when
// exactly one owned object matches.
func TestEnsureDeletesExtrasWhenOneMatches(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	hashKey := "example.com/component-hash"

	built, err := newManagedBuild(owner)(context.Background())
	require.NoError(t, err)
	hasher := hash.NewObjectHash()
	wantHash := hasher.Hash(built)

	matching := &corev1.Service{
		Name:      "test",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: mergeMaps(ownerAnnotation(conv, owner), map[string]string{hashKey: wantHash}),
	}
	extra := &corev1.Service{
		Name:      "extra",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: ownerAnnotation(conv, owner),
	}

	b, client, closeCache := newManagedResource(t, conv, matching, extra)
	defer closeCache()

	m := NewManaged(b, ctxManagedOwner, hashKey, newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())

	_, err = client.Resource(managedServiceGVR).Namespace("test").Get(context.Background(), "extra", metav1.GetOptions{})
	require.Error(t, err, "extra object should have been deleted")

	live := getManagedService(t, client, types.NamespacedName{Namespace: "test", Name: "test"})
	require.Equal(t, wantHash, live.GetAnnotations()[hashKey], "matching object should be untouched")
}

// TestEnsureDeletesExtrasWithDeleteOptions verifies that Ensure passes
// Managed.DeleteOptions to the deletes of extra objects.
func TestEnsureDeletesExtrasWithDeleteOptions(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	hashKey := "example.com/component-hash"
	built, err := newManagedBuild(owner)(context.Background())
	require.NoError(t, err)
	wantHash := hash.NewObjectHash().Hash(built)
	labels := map[string]string{managedComponentLabel: "the-main-service-component"}
	matching := &corev1.Service{
		Name: "test", Namespace: "test", Labels: labels,
		Annotations: mergeMaps(ownerAnnotation(conv, owner), map[string]string{hashKey: wantHash}),
	}
	extra := &corev1.Service{Name: "extra", Namespace: "test", Labels: labels, Annotations: ownerAnnotation(conv, owner)}

	b, client, closeCache := newManagedResource(t, conv, matching, extra)
	defer closeCache()
	rp, ok := client.(reactorPrepender)
	require.True(t, ok)
	var policies []*metav1.DeletionPropagation
	rp.PrependReactor("delete", "services", func(action clientgotesting.Action) (bool, runtime.Object, error) {
		policies = append(policies, action.(clientgotesting.DeleteAction).GetDeleteOptions().PropagationPolicy)
		return false, nil, nil
	})

	m := NewManaged(b, ctxManagedOwner, hashKey, newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector).
		WithDeleteOptions(resource.WithPropagation(metav1.DeletePropagationBackground))
	ctx, ctrls := newManagedCtx(owner)
	state.Run(ctx, m.Ensure())

	require.Zero(t, ctrls.RequeueErrCallCount())
	require.Len(t, policies, 1)
	require.NotNil(t, policies[0])
	require.Equal(t, metav1.DeletePropagationBackground, *policies[0])
}

// TestEnsureBuildErrorRequeuesAndStops verifies that a Build error requeues
// via RequeueErr and stops the pipeline before any apply or delete happens.
func TestEnsureBuildErrorRequeuesAndStops(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, _, closeCache := newManagedResource(t, conv)
	defer closeCache()

	simulatedErr := errors.New("simulated build failure")

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash",
		func(_ context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
			return nil, simulatedErr
		}).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))

	require.NotPanics(t, func() {
		state.Run(ctx, pipeline)
	})

	require.False(t, nextCalled, "pipeline must stop when Build fails")
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
	require.Equal(t, simulatedErr, ctrls.RequeueErrArgsForCall(0))
}

// TestLoadFillsContextKey verifies that Load lists owned objects the same
// way Ensure does and sets them into the given context key.
func TestLoadFillsContextKey(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	existing := &corev1.Service{
		Name:      "test",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: ownerAnnotation(conv, owner),
	}
	unrelated := &corev1.Service{
		Name:      "unrelated",
		Namespace: "test",
	}

	b, _, closeCache := newManagedResource(t, conv, existing, unrelated)
	defer closeCache()

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash", newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	var loaded []*corev1.Service
	pipeline := state.Sequence(m.Load(ctxManagedOwned), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		loaded = ctxManagedOwned.MustValue(ctx)
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.True(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Len(t, loaded, 1)
	require.Equal(t, "test", loaded[0].GetName())
}

// TestEnsureDeletesNilAnnotationExtraExactlyOnce verifies that an owned
// object whose GetAnnotations() returns a genuinely nil map -- as opposed
// to a non-nil map that's simply missing HashKey -- is partitioned into
// "extra" exactly once, so Resource.Delete is called on it exactly once. A
// double-append would call Delete on it twice, and the fake client's
// second DELETE fails NotFound, which Ensure surfaces as a RequeueErr
// that stops the pipeline. Asserting no requeue and that the pipeline
// continued, together with the object actually being gone, is sufficient
// proof there was no double-delete.
//
// A nil-annotations object can't reach Ensure's owned set through
// resource.Resource.OwnerIndex() as installed by newManagedResource. That
// index's Fn derives ownership from the owner-prefixed annotation on the
// very same GetAnnotations() map, so an object with no annotations at all
// is never indexed under any owner. This test instead installs a custom
// index under the same index Name (Name is the only thing Cache.ByIndex
// actually consults -- see informers.Index). Its Fn defers to the real
// Resource.OwnerIndex().Fn for every object except the nil-annotations one,
// which it always attributes to owner -- simulating the only way such an
// object could plausibly end up "owned".
func TestEnsureDeletesNilAnnotationExtraExactlyOnce(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	hashKey := "example.com/component-hash"

	built, err := newManagedBuild(owner)(context.Background())
	require.NoError(t, err)
	hasher := hash.NewObjectHash()
	wantHash := hasher.Hash(built)

	matching := &corev1.Service{
		Name:      "test",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: mergeMaps(ownerAnnotation(conv, owner), map[string]string{hashKey: wantHash}),
	}
	nilAnnotationExtra := &corev1.Service{
		Name:      "extra-nil-annotations",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: nil,
	}

	scheme := newManagedTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, matching, nilAnnotationExtra)

	seedResource := resource.New[*corev1.Service](conv, nil, client, managedServiceGVR, newManagedServicePatch)
	realIdx := seedResource.OwnerIndex()

	// See the test doc comment: this reuses realIdx.Name (all Cache.ByIndex
	// consults) but overrides Fn so nilAnnotationExtra is attributed to
	// owner despite carrying no annotations at all.
	customIdx := informers.Index[*corev1.Service]{
		Name: realIdx.Name,
		Fn: func(k *corev1.Service) []string {
			if k.GetName() == nilAnnotationExtra.Name {
				return []string{owner.String()}
			}
			return realIdx.Fn(k)
		},
	}

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	cache := set.Watch[*corev1.Service](cluster, managedServiceGVR, informers.WithIndex(customIdx))
	defer cache.Close()
	waitForManagedSync(t, cache)

	b := resource.New(conv, cache, client, managedServiceGVR, newManagedServicePatch)

	m := NewManaged(b, ctxManagedOwner, hashKey, newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	// Sanity check: the custom index really does surface the
	// nil-annotations object as owned, so the test below actually exercises
	// the partition/delete path it claims to.
	owned, err := m.List(ctx)
	require.NoError(t, err)
	require.Len(t, owned, 2)

	nextCalled := false
	pipeline := state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.True(t, nextCalled, "pipeline must continue; a double-delete would requeue and stop it")
	require.Equal(t, 0, ctrls.RequeueErrCallCount())

	_, err = client.Resource(managedServiceGVR).Namespace("test").Get(context.Background(), nilAnnotationExtra.Name, metav1.GetOptions{})
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err), "nil-annotations extra object should have been deleted")

	live := getManagedService(t, client, types.NamespacedName{Namespace: "test", Name: "test"})
	require.Equal(t, wantHash, live.GetAnnotations()[hashKey], "matching object should be untouched")
}

// TestTeardownContinuesWhenOwnedSetEmpty verifies that Teardown continues
// the pipeline -- without deleting or requeuing anything -- when Owner has
// no owned objects left.
func TestTeardownContinuesWhenOwnedSetEmpty(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, _, closeCache := newManagedResource(t, conv)
	defer closeCache()

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash", newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Teardown(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.True(t, nextCalled, "Teardown should continue when there is nothing owned")
	require.Equal(t, 0, ctrls.RequeueCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
}

// TestTeardownDeletesOwnedAndRequeues verifies that Teardown issues
// Resource.Delete for every owned object and then requeues. It never
// continues the pipeline in the same pass it issued deletes, since the
// objects it just asked the API server to delete are not necessarily gone
// yet.
func TestTeardownDeletesOwnedAndRequeues(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	owned1 := &corev1.Service{
		Name:      "owned-1",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: ownerAnnotation(conv, owner),
	}
	owned2 := &corev1.Service{
		Name:      "owned-2",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: ownerAnnotation(conv, owner),
	}

	b, client, closeCache := newManagedResource(t, conv, owned1, owned2)
	defer closeCache()

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash", newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Teardown(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled, "Teardown must not fall through to next in the same pass it issued deletes")
	require.Equal(t, 1, ctrls.RequeueCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())

	_, err := client.Resource(managedServiceGVR).Namespace("test").Get(context.Background(), owned1.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "owned-1 should have been deleted")
	_, err = client.Resource(managedServiceGVR).Namespace("test").Get(context.Background(), owned2.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "owned-2 should have been deleted")
}

// TestTeardownDeleteErrorRequeuesErr verifies that an error from
// Resource.Delete requeues via RequeueErr and stops immediately, without
// continuing the pipeline.
func TestTeardownDeleteErrorRequeuesErr(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	owned := &corev1.Service{
		Name:      "owned-1",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: ownerAnnotation(conv, owner),
	}

	b, client, closeCache := newManagedResource(t, conv, owned)
	defer closeCache()

	// Force the delete call Teardown issues to fail, simulating a live API
	// error (e.g. a transient server error) rather than relying on timing
	// against the fake client's own informer sync. clientfake's returned
	// dynamic.Interface wraps *dynamicfake.FakeDynamicClient in an
	// unexported type, so a reactorPrepender interface (matching
	// testing.Fake.PrependReactor, promoted through the embedding) is
	// asserted against instead of the concrete type.
	simulatedErr := errors.New("simulated delete failure")
	rp, ok := client.(reactorPrepender)
	require.True(t, ok, "expected the test dynamic client to support PrependReactor")
	rp.PrependReactor("delete", "services", func(clientgotesting.Action) (bool, runtime.Object, error) {
		return true, nil, simulatedErr
	})

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash", newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Teardown(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueCallCount())
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
	require.Equal(t, simulatedErr, ctrls.RequeueErrArgsForCall(0))
}

// TestTeardownToleratesNotFoundFromDelete verifies that a NotFound error
// from Resource.Delete is treated as "already gone" rather than an error.
// List reads the owner-indexed informer cache, which routinely lags the API
// server's own deletes, so re-deleting an object a prior pass already
// removed server-side is expected, not exceptional. Teardown should skip the
// NotFound object, still issue Delete for the remaining owned object, and
// requeue exactly once (never RequeueErr), without falling through to next.
func TestTeardownToleratesNotFoundFromDelete(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	owned1 := &corev1.Service{
		Name:      "owned-1",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: ownerAnnotation(conv, owner),
	}
	owned2 := &corev1.Service{
		Name:      "owned-2",
		Namespace: "test",
		Labels: map[string]string{
			managedComponentLabel: "the-main-service-component",
		},
		Annotations: ownerAnnotation(conv, owner),
	}

	b, client, closeCache := newManagedResource(t, conv, owned1, owned2)
	defer closeCache()

	// Force the delete call for owned-1 to fail with NotFound, simulating a
	// server-side delete the cache hasn't caught up with yet, while letting
	// owned-2's delete proceed normally against the fake client.
	rp, ok := client.(reactorPrepender)
	require.True(t, ok, "expected the test dynamic client to support PrependReactor")
	rp.PrependReactor("delete", "services", func(action clientgotesting.Action) (bool, runtime.Object, error) {
		da, ok := action.(clientgotesting.DeleteAction)
		if ok && da.GetName() == owned1.Name {
			return true, nil, apierrors.NewNotFound(managedServiceGVR.GroupResource(), owned1.Name)
		}
		return false, nil, nil
	})

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash", newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Teardown(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled, "Teardown must not fall through to next in the same pass it issued deletes")
	require.Equal(t, 1, ctrls.RequeueCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())

	_, err := client.Resource(managedServiceGVR).Namespace("test").Get(context.Background(), owned2.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "owned-2 should have been deleted")
}

// TestTeardownRequeuesErrOnIndexError verifies that Teardown propagates an
// index error from list (here, a Cache built without
// Resource.OwnerIndex() installed) by requeuing via RequeueErr and
// terminating. It must not treat the error as "zero owned objects" and
// fall through to whatever a caller composes after Teardown (ordinarily the
// step that removes the owner's finalizer), which would orphan the objects
// this Managed actually owns.
func TestTeardownRequeuesErrOnIndexError(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, _, closeCache := newManagedResourceNoIndex(t, conv)
	defer closeCache()

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash", newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Teardown(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled, "Teardown must not continue (and so must not reach finalizer removal) on an index error")
	require.Equal(t, 0, ctrls.RequeueCallCount())
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
}

// TestEnsureRequeuesErrOnIndexError verifies that Ensure propagates a list
// index error via RequeueErr and terminates, rather than treating it as
// zero owned objects and proceeding to Build/apply.
func TestEnsureRequeuesErrOnIndexError(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, _, closeCache := newManagedResourceNoIndex(t, conv)
	defer closeCache()

	buildCalled := false
	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash",
		func(ctx context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
			buildCalled = true
			return newManagedBuild(owner)(ctx)
		}).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled, "Ensure must not continue on an index error")
	require.False(t, buildCalled, "Ensure must not call Build once list has already failed")
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
}

// TestLoadRequeuesErrOnIndexError verifies that Load propagates a list
// index error via RequeueErr and terminates, without setting its context
// key or continuing the pipeline.
func TestLoadRequeuesErrOnIndexError(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, _, closeCache := newManagedResourceNoIndex(t, conv)
	defer closeCache()

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash", newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Load(ctxManagedOwned), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled, "Load must not continue on an index error")
	require.Equal(t, 1, ctrls.RequeueErrCallCount())
}

// TestEnsureBuildAPIStatusErrorRoutesToRequeueAPIErr verifies that a Build
// error satisfying apierrors.APIStatus routes through RequeueAPIErr rather
// than RequeueErr, per the Build field's error-routing doc.
func TestEnsureBuildAPIStatusErrorRoutesToRequeueAPIErr(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, _, closeCache := newManagedResource(t, conv)
	defer closeCache()

	apiErr := apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Service").GroupKind(), "test", nil)

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash",
		func(_ context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
			return nil, apiErr
		}).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	nextCalled := false
	pipeline := state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalled = true
		return ctx
	}))
	state.Run(ctx, pipeline)

	require.False(t, nextCalled)
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 1, ctrls.RequeueAPIErrCallCount())
	require.Equal(t, apiErr, ctrls.RequeueAPIErrArgsForCall(0))
}

// TestEnsureBuildAPIStatusErrorRequeuesRateLimited verifies the effect
// RequeueAPIErr routing is meant to achieve: an API status error (Invalid)
// from Build requeues rate-limited and never ends the pass via Done. This
// wires the real queue.Operations (queuefake.FakeInterface does not
// replicate its policy) into context, mirroring queue's own
// TestOperationsRequeueAPIErrFiresExactlyOnce.
func TestEnsureBuildAPIStatusErrorRequeuesRateLimited(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, _, closeCache := newManagedResource(t, conv)
	defer closeCache()

	apiErr := apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Service").GroupKind(), "test", nil)

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash",
		func(_ context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
			return nil, apiErr
		}).
		WithSelector(newManagedComponentSelector)

	var doneCalls int
	var requeueDurations []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = ctxManagedOwner.WithValue(ctx, owner)
	ops := queue.NewOperations(func() { doneCalls++ }, func(d time.Duration) { requeueDurations = append(requeueDurations, d) }, cancel)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ops)

	state.Run(ctx, m.Ensure())

	require.Zero(t, doneCalls, "an API status error must never end the pass via Done")
	require.Equal(t, []time.Duration{0}, requeueDurations, "an API status error must requeue rate-limited")
}

// TestEnsureBuildPlainErrorRoutesToRequeueErr verifies that a Build error
// not satisfying apierrors.APIStatus still routes through RequeueErr, not
// RequeueAPIErr.
func TestEnsureBuildPlainErrorRoutesToRequeueErr(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedComponentLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	b, _, closeCache := newManagedResource(t, conv)
	defer closeCache()

	plainErr := errors.New("simulated non-api build failure")

	m := NewManaged(b, ctxManagedOwner, "example.com/component-hash",
		func(_ context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
			return nil, plainErr
		}).
		WithSelector(newManagedComponentSelector)

	ctx, ctrls := newManagedCtx(owner)

	state.Run(ctx, m.Ensure())

	require.Equal(t, 1, ctrls.RequeueErrCallCount())
	require.Equal(t, plainErr, ctrls.RequeueErrArgsForCall(0))
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
}

// namedPatchStub satisfies namedPatch directly, without embedding any
// client-go apply configuration type, so a test exercising the getter
// path never depends on unstructured conversion succeeding. Fn is an
// exported field runtime.DefaultUnstructuredConverter cannot convert, so
// a test that accidentally fell back to the marshal-based path fails
// loudly instead of silently passing for the wrong reason.
type namedPatchStub struct {
	Name      *string
	Namespace *string
	Fn        func()
}

func (p *namedPatchStub) GetName() *string      { return p.Name }
func (p *namedPatchStub) GetNamespace() *string { return p.Namespace }

// TestObjectNameGetterPath verifies that objectName reads name and
// namespace off the namedPatch getters without depending on
// runtime.DefaultUnstructuredConverter succeeding. namedPatchStub's Fn
// field would fail that conversion, so a passing result here can only
// come from the getter path.
func TestObjectNameGetterPath(t *testing.T) {
	patch := &namedPatchStub{Name: new("svc"), Namespace: new("test"), Fn: func() {}}

	nn, err := objectName(patch)
	require.NoError(t, err)
	require.Equal(t, types.NamespacedName{Namespace: "test", Name: "svc"}, nn)
}

// TestObjectNameGetterPathNilNamespace verifies that a nil Namespace
// getter reads as "", valid for a cluster-scoped object, rather than
// erroring or panicking.
func TestObjectNameGetterPathNilNamespace(t *testing.T) {
	patch := &namedPatchStub{Name: new("cluster-role"), Namespace: nil, Fn: func() {}}

	nn, err := objectName(patch)
	require.NoError(t, err)
	require.Equal(t, types.NamespacedName{Namespace: "", Name: "cluster-role"}, nn)
}

// objectNameFallbackPatch has no GetName/GetNamespace methods, so
// objectName must fall back to runtime.DefaultUnstructuredConverter to
// read its name and namespace.
type objectNameFallbackPatch struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
}

// TestObjectNameFallbackPath verifies that objectName still resolves a
// name and namespace via ToUnstructured for a patch type that doesn't
// implement namedPatch.
func TestObjectNameFallbackPath(t *testing.T) {
	patch := &objectNameFallbackPatch{}
	patch.Metadata.Name = "cm"
	patch.Metadata.Namespace = "default"

	nn, err := objectName(patch)
	require.NoError(t, err)
	require.Equal(t, types.NamespacedName{Namespace: "default", Name: "cm"}, nn)
}

// TestObjectNameNilNameFallsBackToFallbackError verifies that a nil Name
// getter is treated as "no name": objectName skips the getter path
// entirely and falls back to ToUnstructured, which surfaces the same
// conversion error it always would for namedPatchStub's unmarshalable Fn
// field -- proving the fallback, not a new local check, is what runs.
func TestObjectNameNilNameFallsBackToFallbackError(t *testing.T) {
	patch := &namedPatchStub{Name: nil, Namespace: new("test"), Fn: func() {}}

	_, err := objectName(patch)
	require.Error(t, err)
}

// TestObjectNameEmptyNameFallsBackToFallbackError verifies the same
// fallthrough for an empty (as opposed to nil) Name pointer.
func TestObjectNameEmptyNameFallsBackToFallbackError(t *testing.T) {
	patch := &namedPatchStub{Name: new(""), Namespace: new("test"), Fn: func() {}}

	_, err := objectName(patch)
	require.Error(t, err)
}

var managedHookConv = resource.Conventions{
	FieldManager:          "test-controller",
	ManagedLabel:          managedComponentLabel,
	OwnerAnnotationPrefix: "example.com/owned-by-",
}

const managedHookHashKey = "example.com/component-hash"

func managedHookService(name, hashValue string, owner types.NamespacedName) *corev1.Service {
	ann := ownerAnnotation(managedHookConv, owner)
	if hashValue != "" {
		ann[managedHookHashKey] = hashValue
	}
	return &corev1.Service{
		Name:        name,
		Namespace:   "test",
		Labels:      map[string]string{managedComponentLabel: "the-main-service-component"},
		Annotations: ann,
	}
}

func managedHookWantHash(t *testing.T, owner types.NamespacedName) string {
	t.Helper()
	built, err := newManagedBuild(owner)(context.Background())
	require.NoError(t, err)
	return hash.NewObjectHash().Hash(built)
}

func newManagedHookManaged(
	b *resource.Resource[*corev1.Service, *applycorev1.ServiceApplyConfiguration],
	owner types.NamespacedName,
) *Managed[*corev1.Service, *applycorev1.ServiceApplyConfiguration] {
	return NewManaged(b, ctxManagedOwner, managedHookHashKey, newManagedBuild(owner)).
		WithSelector(newManagedComponentSelector)
}

func TestNewManagedPanicsOnMissingArgument(t *testing.T) {
	b, _, closeCache := newManagedResource(t, managedHookConv)
	defer closeCache()
	build := newManagedBuild(types.NamespacedName{Namespace: "test", Name: "owner"})

	require.PanicsWithValue(t, "component.NewManaged: nil Resource", func() {
		NewManaged[*corev1.Service](nil, ctxManagedOwner, managedHookHashKey, build)
	})
	require.PanicsWithValue(t, "component.NewManaged: nil owner", func() {
		NewManaged(b, nil, managedHookHashKey, build)
	})
	require.PanicsWithValue(t, "component.NewManaged: empty hashKey", func() {
		NewManaged(b, ctxManagedOwner, "", build)
	})
	require.PanicsWithValue(t, "component.NewManaged: nil build", func() {
		NewManaged(b, ctxManagedOwner, managedHookHashKey, nil)
	})
}

func countActions(client dynamic.Interface, verb string) int {
	n := 0
	for _, a := range client.(interface {
		Actions() []clientgotesting.Action
	}).Actions() {
		if a.Matches(verb, "services") {
			n++
		}
	}
	return n
}

func TestEnsureCurrentSetOnSingleMatch(t *testing.T) {
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	wantHash := managedHookWantHash(t, owner)
	current := ctxkey.New[*corev1.Service]()

	for name, tc := range map[string]struct {
		existing []runtime.Object
		wantSet  bool
	}{
		"zero": {},
		"one":  {existing: []runtime.Object{managedHookService("test", wantHash, owner)}, wantSet: true},
		"two": {existing: []runtime.Object{
			managedHookService("test", wantHash, owner),
			managedHookService("test2", wantHash, owner),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			b, _, closeCache := newManagedResource(t, managedHookConv, tc.existing...)
			defer closeCache()
			m := newManagedHookManaged(b, owner).WithCurrent(current)

			ctx, _ := newManagedCtx(owner)
			var got *corev1.Service
			var ok bool
			nextCalls := 0
			state.Run(ctx, state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
				nextCalls++
				got, ok = current.Value(ctx)
				return ctx
			})))
			require.Equal(t, 1, nextCalls)
			require.Equal(t, tc.wantSet, ok)
			if tc.wantSet {
				require.Equal(t, "test", got.GetName())
			}
		})
	}
}

func TestEnsureOnAppliedRunsBeforeRest(t *testing.T) {
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	t.Run("terminal", func(t *testing.T) {
		b, client, closeCache := newManagedResource(t, managedHookConv)
		defer closeCache()
		m := newManagedHookManaged(b, owner).OnApplied(state.NewStepFunc(func(ctx context.Context, _ state.Step) state.Step {
			queue.NewQueueOperationsCtx().RequeueAfter(ctx, time.Second)
			return nil
		}))

		ctx, ctrls := newManagedCtx(owner)
		nextCalls := 0
		state.Run(ctx, state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
			nextCalls++
			return ctx
		})))
		require.Equal(t, 0, nextCalls)
		require.Equal(t, 1, countActions(client, "patch"))
		require.Equal(t, 1, ctrls.RequeueAfterCallCount())
		require.Equal(t, time.Second, ctrls.RequeueAfterArgsForCall(0))
		require.Equal(t, 0, ctrls.RequeueCallCount())
		require.Equal(t, 0, ctrls.RequeueErrCallCount())
		require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	})

	t.Run("continuing", func(t *testing.T) {
		b, client, closeCache := newManagedResource(t, managedHookConv)
		defer closeCache()
		hookCalls := 0
		m := newManagedHookManaged(b, owner).OnApplied(state.Do(func(ctx context.Context) context.Context {
			hookCalls++
			return ctx
		}))

		ctx, ctrls := newManagedCtx(owner)
		nextCalls := 0
		state.Run(ctx, state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
			nextCalls++
			return ctx
		})))
		require.Equal(t, 1, hookCalls)
		require.Equal(t, 1, nextCalls)
		require.Equal(t, 1, countActions(client, "patch"))
		require.Equal(t, 0, ctrls.RequeueAfterCallCount())
		require.Equal(t, 0, ctrls.RequeueErrCallCount())
	})
}

func TestEnsureOnMultipleMatches(t *testing.T) {
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	wantHash := managedHookWantHash(t, owner)

	b, client, closeCache := newManagedResource(t, managedHookConv,
		managedHookService("test", wantHash, owner),
		managedHookService("test2", wantHash, owner),
		managedHookService("extra", "", owner),
	)
	defer closeCache()
	m := newManagedHookManaged(b, owner).OnMultipleMatches(state.NewStepFunc(func(ctx context.Context, _ state.Step) state.Step {
		queue.NewQueueOperationsCtx().Requeue(ctx)
		return nil
	}))

	ctx, ctrls := newManagedCtx(owner)
	nextCalls := 0
	state.Run(ctx, state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalls++
		return ctx
	})))
	require.Equal(t, 0, nextCalls)
	require.Equal(t, 1, ctrls.RequeueCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, countActions(client, "patch"))
	require.Equal(t, 0, countActions(client, "delete"))
}

func TestEnsureOnApplyError(t *testing.T) {
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	b, client, closeCache := newManagedResource(t, managedHookConv)
	defer closeCache()

	applyErr := apierrors.NewInternalError(errors.New("boom"))
	client.(reactorPrepender).PrependReactor("patch", "services", func(clientgotesting.Action) (bool, runtime.Object, error) {
		return true, nil, applyErr
	})

	var hookErrs []error
	m := newManagedHookManaged(b, owner).OnApplyError(func(ctx context.Context, err error) {
		hookErrs = append(hookErrs, err)
		queue.NewQueueOperationsCtx().Requeue(ctx)
	})

	ctx, ctrls := newManagedCtx(owner)
	nextCalls := 0
	state.Run(ctx, state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalls++
		return ctx
	})))
	require.Equal(t, 0, nextCalls)
	require.Len(t, hookErrs, 1)
	require.ErrorIs(t, hookErrs[0], applyErr)
	require.Equal(t, 1, ctrls.RequeueCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
}

type serviceManaged = Managed[*corev1.Service, *applycorev1.ServiceApplyConfiguration]

// TestAPIErrorRouting checks that apply and delete errors in Ensure and
// Teardown requeue via RequeueAPIErr when they carry an API status, and via
// RequeueErr otherwise.
func TestAPIErrorRouting(t *testing.T) {
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	wantHash := managedHookWantHash(t, owner)

	errs := map[string]struct {
		err   error
		isAPI bool
	}{
		"api":   {apierrors.NewForbidden(managedServiceGVR.GroupResource(), "extra", errors.New("no")), true},
		"plain": {errors.New("plain failure"), false},
	}
	cases := map[string]struct {
		verb    string
		objects []runtime.Object
		step    func(m *serviceManaged) state.NewStep
	}{
		"ensure/apply": {
			verb: "patch",
			step: func(m *serviceManaged) state.NewStep {
				return m.Ensure()
			},
		},
		"ensure/delete": {
			verb: "delete",
			objects: []runtime.Object{
				managedHookService("test", wantHash, owner),
				managedHookService("extra", "", owner),
			},
			step: func(m *serviceManaged) state.NewStep {
				return m.Ensure()
			},
		},
		"teardown/delete": {
			verb:    "delete",
			objects: []runtime.Object{managedHookService("extra", "", owner)},
			step: func(m *serviceManaged) state.NewStep {
				return m.Teardown()
			},
		},
	}
	for name, tc := range cases {
		for errName, e := range errs {
			t.Run(name+"/"+errName, func(t *testing.T) {
				b, client, closeCache := newManagedResource(t, managedHookConv, tc.objects...)
				defer closeCache()
				client.(reactorPrepender).PrependReactor(tc.verb, "services", func(clientgotesting.Action) (bool, runtime.Object, error) {
					return true, nil, e.err
				})
				m := newManagedHookManaged(b, owner)

				ctx, ctrls := newManagedCtx(owner)
				nextCalls := 0
				state.Run(ctx, state.Sequence(tc.step(m), state.Do(func(ctx context.Context) context.Context {
					nextCalls++
					return ctx
				})))
				require.Equal(t, 0, nextCalls)
				if e.isAPI {
					require.Equal(t, 1, ctrls.RequeueAPIErrCallCount())
					require.Equal(t, 0, ctrls.RequeueErrCallCount())
				} else {
					require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
					require.Equal(t, 1, ctrls.RequeueErrCallCount())
				}
			})
		}
	}
}

// TestEnsureDeleteNotFoundContinues checks that Ensure treats a NotFound from
// deleting an extra as already gone: the cache can still list an object the
// API server has deleted.
func TestEnsureDeleteNotFoundContinues(t *testing.T) {
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	wantHash := managedHookWantHash(t, owner)

	b, client, closeCache := newManagedResource(t, managedHookConv,
		managedHookService("test", wantHash, owner),
		managedHookService("extra", "", owner))
	defer closeCache()
	client.(reactorPrepender).PrependReactor("delete", "services", func(clientgotesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(managedServiceGVR.GroupResource(), "extra")
	})
	m := newManagedHookManaged(b, owner)

	ctx, ctrls := newManagedCtx(owner)
	nextCalls := 0
	state.Run(ctx, state.Sequence(m.Ensure(), state.Do(func(ctx context.Context) context.Context {
		nextCalls++
		return ctx
	})))
	require.Equal(t, 1, nextCalls)
	require.Equal(t, 1, countActions(client, "delete"))
	require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	require.Equal(t, 0, ctrls.RequeueErrCallCount())
}

func TestDiscard(t *testing.T) {
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}
	unlabelled := &corev1.Service{
		Name:        "unlabelled",
		Namespace:   "test",
		Annotations: ownerAnnotation(managedHookConv, owner),
	}

	t.Run("deletes owned and continues", func(t *testing.T) {
		b, client, closeCache := newManagedResource(t, managedHookConv,
			managedHookService("a", "", owner), managedHookService("b", "", owner), unlabelled)
		defer closeCache()
		m := newManagedHookManaged(b, owner)

		ctx, ctrls := newManagedCtx(owner)
		nextCalls := 0
		state.Run(ctx, state.Sequence(m.Discard(), state.Do(func(ctx context.Context) context.Context {
			nextCalls++
			return ctx
		})))
		require.Equal(t, 1, nextCalls)
		require.Equal(t, 2, countActions(client, "delete"))
		require.Equal(t, 0, ctrls.RequeueErrCallCount())
		require.Equal(t, 0, ctrls.RequeueCallCount())
		_, err := client.Resource(managedServiceGVR).Namespace("test").Get(context.Background(), "unlabelled", metav1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("delete failure still continues", func(t *testing.T) {
		b, client, closeCache := newManagedResource(t, managedHookConv,
			managedHookService("a", "", owner), managedHookService("b", "", owner))
		defer closeCache()
		failed := false
		client.(reactorPrepender).PrependReactor("delete", "services", func(clientgotesting.Action) (bool, runtime.Object, error) {
			if failed {
				return false, nil, nil
			}
			failed = true
			return true, nil, apierrors.NewForbidden(managedServiceGVR.GroupResource(), "x", errors.New("no"))
		})
		m := newManagedHookManaged(b, owner)

		ctx, ctrls := newManagedCtx(owner)
		nextCalls := 0
		state.Run(ctx, state.Sequence(m.Discard(), state.Do(func(ctx context.Context) context.Context {
			nextCalls++
			return ctx
		})))
		require.Equal(t, 1, nextCalls)
		require.Equal(t, 2, countActions(client, "delete"))
		require.Equal(t, 0, ctrls.RequeueErrCallCount())
		require.Equal(t, 0, ctrls.RequeueAPIErrCallCount())
	})

	t.Run("not found ignored", func(t *testing.T) {
		b, client, closeCache := newManagedResource(t, managedHookConv, managedHookService("a", "", owner))
		defer closeCache()
		client.(reactorPrepender).PrependReactor("delete", "services", func(clientgotesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(managedServiceGVR.GroupResource(), "a")
		})
		m := newManagedHookManaged(b, owner)

		ctx, ctrls := newManagedCtx(owner)
		nextCalls := 0
		state.Run(ctx, state.Sequence(m.Discard(), state.Do(func(ctx context.Context) context.Context {
			nextCalls++
			return ctx
		})))
		require.Equal(t, 1, nextCalls)
		require.Equal(t, 0, ctrls.RequeueErrCallCount())
	})

	t.Run("list error requeues", func(t *testing.T) {
		b, _, closeCache := newManagedResourceNoIndex(t, managedHookConv)
		defer closeCache()
		m := newManagedHookManaged(b, owner)

		ctx, ctrls := newManagedCtx(owner)
		nextCalls := 0
		state.Run(ctx, state.Sequence(m.Discard(), state.Do(func(ctx context.Context) context.Context {
			nextCalls++
			return ctx
		})))
		require.Equal(t, 0, nextCalls)
		require.Equal(t, 1, ctrls.RequeueErrCallCount())
	})
}
