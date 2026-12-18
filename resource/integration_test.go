package resource_test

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
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

var (
	integrationSecretGVR    = corev1.SchemeGroupVersion.WithResource("secrets")
	integrationConfigMapGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

	// One Owner key shared between the adopt.Config and the component.Managed
	// -- both are just typedctx.MustValueContext[types.NamespacedName] readers, and a real
	// controller has exactly one "the object I'm reconciling" value per pass.
	// Owner and Adoptee are left as typedctx keys deliberately, pinning the
	// typedctx-reader compatibility path -- see the identical comment in
	// adopt/steps_test.go.
	ctxIntegrationOwner   = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
	ctxIntegrationAdoptee = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})
	// ctxIntegrationAdopted and ctxIntegrationLoaded are written to
	// (adopt.New's adopted and component.Managed.Load's parameter, both
	// ctxkey.ContextSet), so they use ctxkey.New directly -- the primary,
	// non-adapted path.
	ctxIntegrationAdopted = ctxkey.New[*corev1.Secret]()
	ctxIntegrationLoaded  = ctxkey.New[[]*corev1.ConfigMap]()
)

func newIntegrationScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func waitForIntegrationSync(t *testing.T, h interface{ WaitForSync(context.Context) bool }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, h.WaitForSync(ctx), "informer did not sync in time")
}

func getIntegrationSecret(t *testing.T, client dynamic.Interface, nn types.NamespacedName) *corev1.Secret {
	t.Helper()
	u, err := client.Resource(integrationSecretGVR).Namespace(nn.Namespace).Get(context.Background(), nn.Name, metav1.GetOptions{})
	require.NoError(t, err)
	s := &corev1.Secret{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, s))
	return s
}

func listIntegrationConfigMaps(t *testing.T, client dynamic.Interface, namespace string) *corev1.ConfigMapList {
	t.Helper()
	u, err := client.Resource(integrationConfigMapGVR).Namespace(namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	list := &corev1.ConfigMapList{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), list))
	return list
}

// TestPipelineAdoptsSecretAndEnsuresConfigMap runs a realistic reconcile
// pipeline over a single fake dynamic client:
//
//	state.Run(ctx, state.AmbientDispatch(
//	    adopt.Adopt(cfg),      // adopt an existing, unlabelled Secret
//	    managed.Load(key),     // snapshot the ConfigMaps this owner already has
//	    managed.Ensure(),      // reconcile the desired ConfigMap into existence
//	    queue.Done,
//	))
//
// with ambient state.AfterOutcome middleware -- mirroring
// handler/composition_test.go's middleware assertions -- to verify that a
// single resource.Conventions value drives two independent resource.Resource
// instances (one over Secrets, one over ConfigMaps) consistently enough for
// adopt.Adopt and component.Managed to compose into one pipeline.
func TestPipelineAdoptsSecretAndEnsuresConfigMap(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "integration-controller",
		ManagedLabel:          "example.com/managed",
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	adoptee := types.NamespacedName{Namespace: "ns", Name: "referenced-secret"}

	// The adoptee: an existing Secret referenced by owner, but not yet
	// labelled or annotated by the controller -- exactly the state adopt.Adopt
	// exists to fix up.
	existingSecret := &corev1.Secret{
		Namespace: adoptee.Namespace, Name: adoptee.Name,
	}

	// An unrelated ConfigMap, managed but owned by a different owner, seeded
	// up front to prove that managed.Load's owner-indexed listing actually
	// filters by owner rather than returning everything in the cache.
	unrelatedConfigMap := &corev1.ConfigMap{
		Namespace: owner.Namespace,
		Name:      "someone-elses-configmap",
		Labels:    conv.ManagedLabels(),
		Annotations: map[string]string{
			conv.OwnerAnnotationKey(types.NamespacedName{Namespace: owner.Namespace, Name: "owner-2"}): adopt.Owned,
		},
	}

	scheme := newIntegrationScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, existingSecret, unrelatedConfigMap)
	cluster := informers.NewCluster(client)
	set := informers.NewSet()

	// adopt Resource: Cache scoped to the managed-label selector, mirroring a
	// controller's real label-filtered watch -- an object that exists in the
	// cluster but isn't yet labelled is invisible to the cache, forcing
	// adopt.Visible's live Exists check, exactly as in
	// adopt.TestAdoptEndToEnd.
	secretSeed := resource.New[*corev1.Secret](conv, nil, client, integrationSecretGVR, func(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
		return applycorev1.Secret(nn.Name, nn.Namespace)
	})
	secretIdx := secretSeed.OwnerIndex()
	secretSelector := labels.SelectorFromSet(conv.ManagedLabels())
	secretCache := set.Watch[*corev1.Secret](cluster, integrationSecretGVR,
		informers.WithIndex(secretIdx), informers.WithSelector(secretSelector))
	defer secretCache.Close()
	waitForIntegrationSync(t, secretCache)

	secretResource := resource.New(conv, secretCache, client, integrationSecretGVR, func(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
		return applycorev1.Secret(nn.Name, nn.Namespace)
	})

	// managed Resource: Cache over ConfigMaps, indexed the same way. No
	// selector is required on the Cache itself -- component.Managed applies
	// its own (default) label selector on top of the owner index when
	// listing.
	configMapSeed := resource.New[*corev1.ConfigMap](conv, nil, client, integrationConfigMapGVR, func(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
		return applycorev1.ConfigMap(nn.Name, nn.Namespace)
	})
	configMapIdx := configMapSeed.OwnerIndex()
	configMapCache := set.Watch[*corev1.ConfigMap](cluster, integrationConfigMapGVR, informers.WithIndex(configMapIdx))
	defer configMapCache.Close()
	waitForIntegrationSync(t, configMapCache)

	configMapResource := resource.New(conv, configMapCache, client, integrationConfigMapGVR, func(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
		return applycorev1.ConfigMap(nn.Name, nn.Namespace)
	})

	adoptedCalls := 0
	adoptCfg := adopt.New(secretResource, ctxIntegrationOwner, ctxIntegrationAdoptee, ctxIntegrationAdopted).
		OnAdopted(func(_ context.Context, _ *corev1.Secret) {
			adoptedCalls++
		})

	const hashKey = "example.com/configmap-hash"
	managed := component.NewManaged(configMapResource, ctxIntegrationOwner, hashKey,
		func(_ context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			return applycorev1.ConfigMap("generated-configmap", owner.Namespace).
				WithLabels(conv.ManagedLabels()).
				WithAnnotations(map[string]string{conv.OwnerAnnotationKey(owner): adopt.Owned}).
				WithData(map[string]string{"key": "value"}), nil
		})

	fakeQueue := &queuefake.FakeInterface{}
	var outcomes []state.Outcome

	ctx := state.WithAmbientMiddleware(context.Background(),
		state.AfterOutcome(func(ctx context.Context, o state.Outcome) context.Context {
			outcomes = append(outcomes, o)
			return ctx
		}))
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, fakeQueue)
	ctx = ctxIntegrationOwner.WithValue(ctx, owner)
	ctx = ctxIntegrationAdoptee.WithValue(ctx, adoptee)

	var loadedAtLoadTime []*corev1.ConfigMap
	state.Run(ctx, state.AmbientDispatch(
		adopt.Adopt(adoptCfg),
		managed.Load(ctxIntegrationLoaded),
		state.Do(func(ctx context.Context) context.Context {
			// Captured here, immediately after Load and before Ensure creates
			// anything, so this reflects exactly what Load saw.
			loadedAtLoadTime = ctxIntegrationLoaded.MustValue(ctx)
			return ctx
		}),
		managed.Ensure(),
		queue.Done,
	))

	// adopt.Adopt: the previously-unlabelled Secret is now visible (managed
	// label) and owned (per-owner annotation) by owner.
	require.Equal(t, 1, adoptedCalls)
	liveSecret := getIntegrationSecret(t, client, adoptee)
	require.Equal(t, conv.ManagedLabels()[conv.ManagedLabel], liveSecret.GetLabels()[conv.ManagedLabel],
		"adopted secret must carry the managed label")
	require.Equal(t, adopt.Owned, liveSecret.GetAnnotations()[conv.OwnerAnnotationKey(owner)],
		"adopted secret must carry the owner annotation")

	// managed.Load: owner-indexed listing at the time Load ran found nothing
	// of owner's -- the unrelated ConfigMap (owned by owner-2) is correctly
	// excluded, and owner's own ConfigMap doesn't exist yet.
	require.NotNil(t, loadedAtLoadTime)
	require.Empty(t, loadedAtLoadTime)

	// managed.Ensure: owner's desired ConfigMap was created, carrying the
	// hash annotation Ensure computed.
	generatedNN := types.NamespacedName{Namespace: owner.Namespace, Name: "generated-configmap"}
	u, err := client.Resource(integrationConfigMapGVR).Namespace(generatedNN.Namespace).Get(context.Background(), generatedNN.Name, metav1.GetOptions{})
	require.NoError(t, err)
	liveConfigMap := &corev1.ConfigMap{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, liveConfigMap))
	require.NotEmpty(t, liveConfigMap.GetAnnotations()[hashKey], "expected Ensure to stamp the hash annotation")

	// The unrelated ConfigMap was left alone -- Ensure never touches objects
	// outside owner's indexed set.
	list := listIntegrationConfigMaps(t, client, owner.Namespace)
	require.Len(t, list.Items, 2, "expected the unrelated ConfigMap plus the newly-generated one")

	// queue.Done fired exactly once, and the outcome middleware observed the
	// termination it recorded.
	require.Equal(t, 1, fakeQueue.DoneCallCount())
	require.Equal(t, 0, fakeQueue.RequeueErrCallCount())
	require.Equal(t, 0, fakeQueue.RequeueAPIErrCallCount())

	require.NotEmpty(t, outcomes)
	last := outcomes[len(outcomes)-1]
	require.Equal(t, state.OutcomeTerminated, last.Kind)
	require.Equal(t, "done", last.Detail)
}
