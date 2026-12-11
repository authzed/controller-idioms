package graph_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/adopt"
	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/graph"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

var (
	graphSecretGVR    = corev1.SchemeGroupVersion.WithResource("secrets")
	graphConfigMapGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

	ctxGraphOwner   = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
	ctxGraphAdoptee = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
	ctxGraphAdopted = ctxkey.New[*corev1.Secret]()
)

func newGraphScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func waitForGraphSync(t *testing.T, h interface{ WaitForSync(context.Context) bool }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, h.WaitForSync(ctx), "informer did not sync in time")
}

func getGraphSecret(t *testing.T, client dynamic.Interface, nn types.NamespacedName) *corev1.Secret {
	t.Helper()
	u, err := client.Resource(graphSecretGVR).Namespace(nn.Namespace).Get(context.Background(), nn.Name, metav1.GetOptions{})
	require.NoError(t, err)
	s := &corev1.Secret{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, s))
	return s
}

func listGraphConfigMaps(t *testing.T, client dynamic.Interface, namespace string) *corev1.ConfigMapList {
	t.Helper()
	u, err := client.Resource(graphConfigMapGVR).Namespace(namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	list := &corev1.ConfigMapList{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), list))
	return list
}

// graphFixture bundles the two-resource setup shared by this file's tests:
// a References Secret edge (adopting an existing, unlabelled Secret) plus
// an Owns ConfigMap edge (reconciling a generated ConfigMap) over one
// client/fake dynamic client -- mirroring resource/integration_test.go's
// TestPipelineAdoptsSecretAndEnsuresConfigMap fixture.
type graphFixture struct {
	client   dynamic.Interface
	conv     resource.Conventions
	owner    types.NamespacedName
	adoptee  types.NamespacedName
	adoptCfg *adopt.Config[*corev1.Secret, *applycorev1.SecretApplyConfiguration]
	managed  *component.Managed[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]
	hashKey  string
}

func newGraphFixture(t *testing.T, extraObjs ...runtime.Object) *graphFixture {
	t.Helper()

	conv := resource.Conventions{
		FieldManager:          "graph-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "referenced-secret"}

	existingSecret := &corev1.Secret{
		Namespace: adoptee.Namespace, Name: adoptee.Name,
	}

	scheme := newGraphScheme(t)
	objs := append([]runtime.Object{existingSecret}, extraObjs...)
	client := clientfake.NewFakeDynamicClient(scheme, objs...)
	cluster := informers.NewCluster(client)
	set := informers.NewSet()

	secretSeed := resource.New[*corev1.Secret](conv, nil, client, graphSecretGVR, func(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
		return applycorev1.Secret(nn.Name, nn.Namespace)
	})
	secretIdx := secretSeed.OwnerIndex()
	// Selector-filtered, mirroring a real controller's label-filtered
	// watch (and resource/integration_test.go): the unlabelled existingSecret
	// is invisible to this edge's cache until adopt.Visible labels it,
	// forcing the live Exists check that TestStepsRunsAdoptThenEnsure and
	// TestAdoptOnlyReferencesEdges depend on.
	secretSelector := labels.SelectorFromSet(conv.ManagedLabels())
	secretCache := set.Watch[*corev1.Secret](cluster, graphSecretGVR,
		informers.WithIndex(secretIdx), informers.WithSelector(secretSelector))
	t.Cleanup(secretCache.Close)
	waitForGraphSync(t, secretCache)

	secretResource := resource.New(conv, secretCache, client, graphSecretGVR, func(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
		return applycorev1.Secret(nn.Name, nn.Namespace)
	})

	configMapSeed := resource.New[*corev1.ConfigMap](conv, nil, client, graphConfigMapGVR, func(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
		return applycorev1.ConfigMap(nn.Name, nn.Namespace)
	})
	configMapIdx := configMapSeed.OwnerIndex()
	configMapCache := set.Watch[*corev1.ConfigMap](cluster, graphConfigMapGVR, informers.WithIndex(configMapIdx))
	t.Cleanup(configMapCache.Close)
	waitForGraphSync(t, configMapCache)

	configMapResource := resource.New(conv, configMapCache, client, graphConfigMapGVR, func(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
		return applycorev1.ConfigMap(nn.Name, nn.Namespace)
	})

	adoptCfg := adopt.New(secretResource, ctxGraphOwner, ctxGraphAdoptee, ctxGraphAdopted)

	const hashKey = "example.com/configmap-hash"
	managed := component.NewManaged(configMapResource, ctxGraphOwner, hashKey,
		func(_ context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			return applycorev1.ConfigMap("generated-configmap", owner.Namespace).
				WithLabels(conv.ManagedLabels()).
				WithAnnotations(map[string]string{conv.OwnerAnnotationKey(owner): adopt.Owned}).
				WithData(map[string]string{"key": "value"}), nil
		})

	return &graphFixture{
		client:   client,
		conv:     conv,
		owner:    owner,
		adoptee:  adoptee,
		adoptCfg: adoptCfg,
		managed:  managed,
		hashKey:  hashKey,
	}
}

// baseCtx returns a context carrying the owner/adoptee values and a fake
// queue, mirroring resource/integration_test.go's setup.
func (f *graphFixture) baseCtx(fakeQueue *queuefake.FakeInterface) context.Context {
	ctx := context.Background()
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, fakeQueue)
	ctx = ctxGraphOwner.WithValue(ctx, f.owner)
	ctx = ctxGraphAdoptee.WithValue(ctx, f.adoptee)
	return ctx
}

// TestStepsRunsAdoptThenEnsure verifies that (*Graph).Steps composes a
// References edge's adoption and an Owns edge's reconciliation into one
// pipeline: after running it, the referenced Secret is adopted (managed
// label + owner annotation) and the owned ConfigMap exists with its hash
// annotation, and the fake queue's Done fired exactly once.
func TestStepsRunsAdoptThenEnsure(t *testing.T) {
	f := newGraphFixture(t)

	g := graph.Define(
		graph.References(f.adoptCfg),
		graph.Owns(f.managed),
	)

	fakeQueue := &queuefake.FakeInterface{}
	ctx := f.baseCtx(fakeQueue)

	state.Run(ctx, state.Sequence(g.Steps(), queue.Done))

	liveSecret := getGraphSecret(t, f.client, f.adoptee)
	require.Equal(t, f.conv.ManagedLabels()[f.conv.ManagedLabel], liveSecret.GetLabels()[f.conv.ManagedLabel],
		"adopted secret must carry the managed label")
	require.Equal(t, adopt.Owned, liveSecret.GetAnnotations()[f.conv.OwnerAnnotationKey(f.owner)],
		"adopted secret must carry the owner annotation")

	generatedNN := types.NamespacedName{Namespace: f.owner.Namespace, Name: "generated-configmap"}
	u, err := f.client.Resource(graphConfigMapGVR).Namespace(generatedNN.Namespace).Get(context.Background(), generatedNN.Name, metav1.GetOptions{})
	require.NoError(t, err)
	liveConfigMap := &corev1.ConfigMap{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, liveConfigMap))
	require.NotEmpty(t, liveConfigMap.GetAnnotations()[f.hashKey], "expected EnsureOwned to stamp the hash annotation")

	require.Equal(t, 1, fakeQueue.DoneCallCount())
}

// TestAdoptOnlyReferencesEdges verifies that a Graph declaring only a
// References edge still runs to completion: (*Graph).EnsureOwned is a
// no-op for the absent Owns kind, so the pipeline continues past it and
// reaches queue.Done, while the References edge's adoption still happens.
func TestAdoptOnlyReferencesEdges(t *testing.T) {
	f := newGraphFixture(t)

	g := graph.Define(graph.References(f.adoptCfg))

	fakeQueue := &queuefake.FakeInterface{}
	ctx := f.baseCtx(fakeQueue)

	state.Run(ctx, state.Sequence(g.Steps(), queue.Done))

	liveSecret := getGraphSecret(t, f.client, f.adoptee)
	require.Equal(t, f.conv.ManagedLabels()[f.conv.ManagedLabel], liveSecret.GetLabels()[f.conv.ManagedLabel],
		"adopted secret must carry the managed label")
	require.Equal(t, adopt.Owned, liveSecret.GetAnnotations()[f.conv.OwnerAnnotationKey(f.owner)],
		"adopted secret must carry the owner annotation")

	list := listGraphConfigMaps(t, f.client, f.owner.Namespace)
	require.Empty(t, list.Items, "no Owns edge means EnsureOwned must not create anything")

	require.Equal(t, 1, fakeQueue.DoneCallCount())
}

// TestEnsureOnlyOwnsEdges verifies that a Graph declaring only an Owns
// edge still runs to completion: (*Graph).Adopt is a no-op for the absent
// References kind, so the pipeline continues past it and reaches
// queue.Done, while the Owns edge's reconciliation still happens.
func TestEnsureOnlyOwnsEdges(t *testing.T) {
	f := newGraphFixture(t)

	g := graph.Define(graph.Owns(f.managed))

	fakeQueue := &queuefake.FakeInterface{}
	ctx := f.baseCtx(fakeQueue)

	state.Run(ctx, state.Sequence(g.Steps(), queue.Done))

	generatedNN := types.NamespacedName{Namespace: f.owner.Namespace, Name: "generated-configmap"}
	u, err := f.client.Resource(graphConfigMapGVR).Namespace(generatedNN.Namespace).Get(context.Background(), generatedNN.Name, metav1.GetOptions{})
	require.NoError(t, err)
	liveConfigMap := &corev1.ConfigMap{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, liveConfigMap))
	require.NotEmpty(t, liveConfigMap.GetAnnotations()[f.hashKey], "expected EnsureOwned to stamp the hash annotation")

	// No References edge means the absent (empty-name) Adoptee was never
	// touched: the referenced secret should be untouched by the pipeline.
	liveSecret := getGraphSecret(t, f.client, f.adoptee)
	require.Empty(t, liveSecret.GetLabels()[f.conv.ManagedLabel], "no References edge means Adopt must not label anything")

	require.Equal(t, 1, fakeQueue.DoneCallCount())
}

// TestDefineOrderPreserved verifies that (*Graph).EnsureOwned runs Owns
// edges in the order they were passed to Define: two edges whose Build
// funcs each append a marker to a shared slice should append in Define
// order, not any other order.
func TestDefineOrderPreserved(t *testing.T) {
	f := newGraphFixture(t)

	var order []string

	first := component.NewManaged(f.managed.Resource(), ctxGraphOwner, f.hashKey,
		func(_ context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			order = append(order, "first")
			return applycorev1.ConfigMap("first-configmap", f.owner.Namespace).
				WithLabels(f.conv.ManagedLabels()).
				WithAnnotations(map[string]string{f.conv.OwnerAnnotationKey(f.owner): adopt.Owned}), nil
		})
	second := component.NewManaged(f.managed.Resource(), ctxGraphOwner, f.hashKey,
		func(_ context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			order = append(order, "second")
			return applycorev1.ConfigMap("second-configmap", f.owner.Namespace).
				WithLabels(f.conv.ManagedLabels()).
				WithAnnotations(map[string]string{f.conv.OwnerAnnotationKey(f.owner): adopt.Owned}), nil
		})

	g := graph.Define(graph.Owns(first), graph.Owns(second))

	fakeQueue := &queuefake.FakeInterface{}
	ctx := f.baseCtx(fakeQueue)

	state.Run(ctx, state.Sequence(g.EnsureOwned(), queue.Done))

	require.Equal(t, []string{"first", "second"}, order)
}

func TestBuilderAppliesWatchOptions(t *testing.T) {
	mkSecret := func(ns string) *corev1.Secret {
		return &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "s-" + ns},
		}
	}
	client := clientfake.NewFakeDynamicClient(newGraphScheme(t), mkSecret("ns1"), mkSecret("ns2"))
	set := informers.NewSet()
	cluster := informers.NewCluster(client)

	b := graph.NewBuilder(set, cluster, client, resource.Conventions{
		FieldManager:          "test",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}, informers.WithNamespace("ns1"))

	secrets := b.Resource[*corev1.Secret, *applycorev1.SecretApplyConfiguration](graphSecretGVR,
		func(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
			return applycorev1.Secret(nn.Name, nn.Namespace)
		})
	waitForGraphSync(t, secrets.Cache())
	defer secrets.Cache().Close()

	_, ok := secrets.GetFromCache(types.NamespacedName{Namespace: "ns1", Name: "s-ns1"})
	require.True(t, ok)
	_, ok = secrets.GetFromCache(types.NamespacedName{Namespace: "ns2", Name: "s-ns2"})
	require.False(t, ok)
}
