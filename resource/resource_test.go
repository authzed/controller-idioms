package resource

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applybatchv1 "k8s.io/client-go/applyconfigurations/batch/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	clienttesting "k8s.io/client-go/testing"

	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/informers"
)

var configMapGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func newConfigMapPatch(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
	return applycorev1.ConfigMap(nn.Name, nn.Namespace)
}

func waitForSync(t *testing.T, h interface{ WaitForSync(context.Context) bool }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, h.WaitForSync(ctx), "informer did not sync in time")
}

// TestConventions locks the exact string shapes derived from a Conventions
// value: ManagedLabels' default value, OwnerAnnotationKey's prefix+name
// shape, and OwnerFieldManager's manager-owner-namespace-name shape.
func TestConventions(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns-a", Name: "owner-1"}

	t.Run("ManagedLabels uses explicit value", func(t *testing.T) {
		conv := Conventions{ManagedLabel: "example.com/managed", ManagedLabelValue: "yes"}
		require.Equal(t, map[string]string{"example.com/managed": "yes"}, conv.ManagedLabels())
	})

	t.Run("ManagedLabels defaults value to true", func(t *testing.T) {
		conv := Conventions{ManagedLabel: "example.com/managed"}
		require.Equal(t, map[string]string{"example.com/managed": "true"}, conv.ManagedLabels())
	})

	t.Run("OwnerAnnotationKey is prefix plus owner name", func(t *testing.T) {
		conv := Conventions{OwnerAnnotationPrefix: "example.com/owned-by-"}
		require.Equal(t, "example.com/owned-by-owner-1", conv.OwnerAnnotationKey(owner))
	})

	t.Run("OwnerFieldManager is manager-owner-namespace-name", func(t *testing.T) {
		conv := Conventions{FieldManager: "my-controller"}
		require.Equal(t, "my-controller-owner-ns-a-owner-1", conv.OwnerFieldManager(owner))
	})
}

// TestConventionsOwnerKeys locks OwnerKeys' derivation: one namespace/name
// key per OwnerAnnotationPrefix-prefixed annotation, with the prefix
// trimmed to recover the owner name and the object's own namespace used as
// the owner namespace. Annotations under other prefixes contribute nothing.
func TestConventionsOwnerKeys(t *testing.T) {
	conv := Conventions{OwnerAnnotationPrefix: "example.com/owned-by-"}

	newObj := func(namespace string, annotations map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			Namespace:   namespace,
			Name:        "cm",
			Annotations: annotations,
		}
	}

	t.Run("multiple owners each yield a key in the object's namespace", func(t *testing.T) {
		obj := newObj("ns-a", map[string]string{
			"example.com/owned-by-owner-1": "owned",
			"example.com/owned-by-owner-2": "owned",
		})
		require.ElementsMatch(t, []string{"ns-a/owner-1", "ns-a/owner-2"}, conv.OwnerKeys(obj))
	})

	t.Run("no owner annotations yields no keys", func(t *testing.T) {
		obj := newObj("ns-a", map[string]string{"unrelated": "value"})
		require.Empty(t, conv.OwnerKeys(obj))
	})

	t.Run("foreign prefixes are ignored", func(t *testing.T) {
		obj := newObj("ns-a", map[string]string{
			"other.com/owned-by-owner-1":   "owned",
			"example.com/owned-by-owner-2": "owned",
		})
		require.Equal(t, []string{"ns-a/owner-2"}, conv.OwnerKeys(obj))
	})
}

// TestResourceApply verifies that Apply marshals the apply configuration,
// sends it through the dynamic client's Apply verb with the given field
// manager and force setting, and converts the result to the typed object.
func TestResourceApply(t *testing.T) {
	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme)
	cluster := informers.NewCluster(client)
	set := informers.NewSet()

	conv := Conventions{
		FieldManager: "test-controller",
		ManagedLabel: "example.com/managed",
	}

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer cache.Close()

	b := New(conv, cache, client, configMapGVR, newConfigMapPatch)

	nn := types.NamespacedName{Namespace: "default", Name: "my-config"}
	patch := b.NewPatch(nn).
		WithData(map[string]string{"key": "value"}).
		WithLabels(conv.ManagedLabels())

	result, err := b.Apply(context.Background(), nn, patch, conv.FieldManager, true)
	require.NoError(t, err)
	require.Equal(t, "my-config", result.GetName())
	require.Equal(t, "default", result.GetNamespace())
	require.Equal(t, "value", result.Data["key"])
	require.Equal(t, "true", result.GetLabels()[conv.ManagedLabel])

	// Assert the field manager was actually recorded by the client, which
	// is only possible to observe by reading back the live object's
	// managed fields.
	live, err := client.Resource(configMapGVR).Namespace(nn.Namespace).Get(context.Background(), nn.Name, metav1.GetOptions{})
	require.NoError(t, err)
	managedFields := live.GetManagedFields()
	require.NotEmpty(t, managedFields, "expected managed fields to be recorded")
	found := false
	for _, mf := range managedFields {
		if mf.Manager == conv.FieldManager {
			found = true
		}
	}
	require.True(t, found, "expected field manager %q among managed fields %+v", conv.FieldManager, managedFields)
}

// rawDuration marshals itself from its Raw bytes, and converts itself to
// unstructured as those bytes, as Karpenter's NillableDuration does.
type rawDuration struct{ Raw []byte }

func (d rawDuration) MarshalJSON() ([]byte, error) { return d.Raw, nil }

func (d rawDuration) ToUnstructured() any { return d.Raw }

// selfMarshalingPatch is a ConfigMap apply configuration with a field that
// marshals itself.
type selfMarshalingPatch struct {
	*applycorev1.ConfigMapApplyConfiguration `json:",inline"`
	Expire                                   rawDuration `json:"expire"`
}

func (p *selfMarshalingPatch) WithAnnotations(entries map[string]string) *selfMarshalingPatch {
	p.ConfigMapApplyConfiguration.WithAnnotations(entries)
	return p
}

func (p *selfMarshalingPatch) WithLabels(entries map[string]string) *selfMarshalingPatch {
	p.ConfigMapApplyConfiguration.WithLabels(entries)
	return p
}

// TestResourceApplySendsJSON verifies that Apply sends the patch as its JSON,
// as the API server reads it: a field that marshals itself goes out as what
// it marshals to, not as its Go representation.
func TestResourceApplySendsJSON(t *testing.T) {
	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme)
	var body []byte
	rp, ok := client.(interface {
		PrependReactor(verb, resource string, reaction clienttesting.ReactionFunc)
	})
	require.True(t, ok)
	rp.PrependReactor("patch", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		body = action.(clienttesting.PatchAction).GetPatch()
		return true, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "cm", "namespace": "default"}}}, nil
	})
	b := New[*corev1.ConfigMap](Conventions{FieldManager: "test-controller"}, nil, client, configMapGVR,
		func(nn types.NamespacedName) *selfMarshalingPatch {
			return &selfMarshalingPatch{ConfigMapApplyConfiguration: applycorev1.ConfigMap(nn.Name, nn.Namespace)}
		})

	nn := types.NamespacedName{Namespace: "default", Name: "cm"}
	patch := b.NewPatch(nn)
	patch.Expire = rawDuration{Raw: []byte(`"720h"`)}
	_, err := b.Apply(context.Background(), nn, patch, "test-controller", true)
	require.NoError(t, err)

	var sent map[string]any
	require.NoError(t, json.Unmarshal(body, &sent))
	require.Equal(t, "720h", sent["expire"])
	require.Equal(t, "ConfigMap", sent["kind"])
}

// TestResourceApplyClusterScoped verifies that Apply omits the namespace
// scope on the dynamic client call when nn.Namespace is empty.
func TestResourceApplyClusterScoped(t *testing.T) {
	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme)
	cluster := informers.NewCluster(client)
	set := informers.NewSet()

	conv := Conventions{FieldManager: "test-controller"}

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer cache.Close()

	b := New(conv, cache, client, configMapGVR, newConfigMapPatch)

	nn := types.NamespacedName{Name: "cluster-scoped-config"}
	patch := b.NewPatch(nn).WithData(map[string]string{"key": "value"})

	result, err := b.Apply(context.Background(), nn, patch, conv.FieldManager, true)
	require.NoError(t, err)
	require.Equal(t, "cluster-scoped-config", result.GetName())
	require.Empty(t, result.GetNamespace())
}

// TestResourceExistsAndDelete verifies that Exists performs a live GET
// (distinguishing existing objects, missing objects, and objects present
// only in the cache) and that Delete removes an object from the client.
func TestResourceExistsAndDelete(t *testing.T) {
	existing := &corev1.ConfigMap{
		Namespace: "default", Name: "exists-me",
	}

	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, existing)
	cluster := informers.NewCluster(client)
	set := informers.NewSet()

	conv := Conventions{FieldManager: "test-controller"}

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer cache.Close()

	b := New(conv, cache, client, configMapGVR, newConfigMapPatch)

	existingNN := types.NamespacedName{Namespace: "default", Name: "exists-me"}
	missingNN := types.NamespacedName{Namespace: "default", Name: "does-not-exist"}

	require.NoError(t, b.Exists(context.Background(), existingNN))

	err := b.Exists(context.Background(), missingNN)
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err), "expected NotFound, got %v", err)

	require.NoError(t, b.Delete(context.Background(), existingNN))

	err = b.Exists(context.Background(), existingNN)
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err), "expected NotFound after delete, got %v", err)
}

// TestResourceOwnerIndex verifies that OwnerIndex reproduces
// adopt.OwnerKeysFromMeta's key shape exactly: for each owner-annotation on
// an object, a key of {Namespace: object's own namespace, Name: annotation
// suffix}.String(). It also demonstrates the intended two-step
// construction: obtain the Index from a Resource built without (or before)
// the indexed Cache, then build the real Cache with informers.WithIndex.
func TestResourceOwnerIndex(t *testing.T) {
	const ownerAnnotationPrefix = "example.com/owned-by-"
	owner := types.NamespacedName{Namespace: "default", Name: "owner-1"}
	otherNamespaceOwner := types.NamespacedName{Namespace: "other-ns", Name: "owner-1"}

	owned := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "owned-config",
		Annotations: map[string]string{
			ownerAnnotationPrefix + owner.Name: "owned",
		},
	}
	unrelated := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "unrelated-config",
	}

	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, owned, unrelated)
	cluster := informers.NewCluster(client)
	set := informers.NewSet()

	conv := Conventions{OwnerAnnotationPrefix: ownerAnnotationPrefix}

	// OwnerIndex only reads Conventions, so it can be obtained from a
	// Resource constructed before the real, indexed Cache exists.
	tmp := New[*corev1.ConfigMap](conv, nil, client, configMapGVR, newConfigMapPatch)
	idx := tmp.OwnerIndex()

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, informers.WithIndex(idx))
	defer cache.Close()
	waitForSync(t, cache)

	b := New(conv, cache, client, configMapGVR, newConfigMapPatch)

	results, err := cache.ByIndex(b.OwnerIndex(), owner.String())
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "owned-config", results[0].GetName())

	// The object's own namespace is used for the index key's namespace
	// half, regardless of the owner's actual namespace — matching
	// adopt.OwnerKeysFromMeta, which never inspects the owner's namespace.
	noResults, err := cache.ByIndex(b.OwnerIndex(), otherNamespaceOwner.String())
	require.NoError(t, err)
	require.Empty(t, noResults)
}

// TestResourceByOwnerIndex verifies that ByOwnerIndex reproduces
// cache.ByIndex(b.OwnerIndex(), owner) exactly, as the shared call shape
// Own, Prune, and component.Managed's list all use.
func TestResourceByOwnerIndex(t *testing.T) {
	const ownerAnnotationPrefix = "example.com/owned-by-"
	owner := types.NamespacedName{Namespace: "default", Name: "owner-1"}

	owned := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "owned-config",
		Annotations: map[string]string{
			ownerAnnotationPrefix + owner.Name: "owned",
		},
	}

	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, owned)
	cluster := informers.NewCluster(client)
	set := informers.NewSet()

	conv := Conventions{OwnerAnnotationPrefix: ownerAnnotationPrefix}

	tmp := New[*corev1.ConfigMap](conv, nil, client, configMapGVR, newConfigMapPatch)
	idx := tmp.OwnerIndex()

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, informers.WithIndex(idx))
	defer cache.Close()
	waitForSync(t, cache)

	b := New(conv, cache, client, configMapGVR, newConfigMapPatch)

	results, err := b.ByOwnerIndex(owner.String())
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "owned-config", results[0].GetName())
}

// TestResourceWithOwnerIndex verifies that WithOwnerIndex replaces the index
// OwnerIndex and ByOwnerIndex use, leaving the original Resource unchanged.
func TestResourceWithOwnerIndex(t *testing.T) {
	owned := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "owned-config",
		Labels:    map[string]string{"example.com/owner": "owner-1"},
	}
	custom := informers.Index[*corev1.ConfigMap]{
		Name: "custom-owner",
		Fn: func(cm *corev1.ConfigMap) []string {
			if name, ok := cm.GetLabels()["example.com/owner"]; ok {
				return []string{cm.GetNamespace() + "/" + name}
			}
			return nil
		},
	}

	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme, owned)
	cache := informers.NewSet().Watch[*corev1.ConfigMap](informers.NewCluster(client), configMapGVR, informers.WithIndex(custom))
	defer cache.Close()
	waitForSync(t, cache)

	base := New(Conventions{OwnerAnnotationPrefix: "example.com/owned-by-"}, cache, client, configMapGVR, newConfigMapPatch)
	b := base.WithOwnerIndex(custom)

	require.Equal(t, "custom-owner", b.OwnerIndex().Name)
	require.NotEqual(t, "custom-owner", base.OwnerIndex().Name)
	results, err := b.ByOwnerIndex("default/owner-1")
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "owned-config", results[0].GetName())
}

// TestResourceWithOwnerLookup verifies that ByOwnerIndex answers with the
// lookup WithOwnerLookup sets, called with the owner's key, and that the
// Resource it was made from is unchanged.
func TestResourceWithOwnerLookup(t *testing.T) {
	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme)
	base := New[*corev1.ConfigMap](Conventions{OwnerAnnotationPrefix: "example.com/owned-by-"}, nil, client, configMapGVR, newConfigMapPatch)
	found := &corev1.ConfigMap{}
	found.SetName("found")
	var asked []string
	b := base.WithOwnerLookup(func(owner string) ([]*corev1.ConfigMap, error) {
		asked = append(asked, owner)
		return []*corev1.ConfigMap{found}, nil
	})

	results, err := b.ByOwnerIndex("default/owner-1")
	require.NoError(t, err)
	require.Equal(t, []*corev1.ConfigMap{found}, results)
	require.Equal(t, []string{"default/owner-1"}, asked)
	require.Panics(t, func() { _, _ = base.ByOwnerIndex("default/owner-1") }, "base still reads its (nil) cache")
}

// TestNilCacheResourcePanicsDescriptively verifies that an index-only
// Resource (constructed with a nil cache, per New's doc comment) panics
// with a descriptive message rather than a bare nil dereference. It
// checks both read paths: GetFromCache and ByOwnerIndex.
func TestNilCacheResourcePanicsDescriptively(t *testing.T) {
	const wantMsg = "resource: Resource has no informers.Cache; index-only Resources cannot serve reads — construct one with a cache"

	scheme := newTestScheme(t)
	client := clientfake.NewFakeDynamicClient(scheme)
	conv := Conventions{OwnerAnnotationPrefix: "example.com/owned-by-"}

	b := New[*corev1.ConfigMap](conv, nil, client, configMapGVR, newConfigMapPatch)

	t.Run("GetFromCache", func(t *testing.T) {
		require.PanicsWithValue(t, wantMsg, func() {
			b.GetFromCache(types.NamespacedName{Namespace: "default", Name: "whatever"})
		})
	})

	t.Run("ByOwnerIndex", func(t *testing.T) {
		require.PanicsWithValue(t, wantMsg, func() {
			_, _ = b.ByOwnerIndex("default/owner-1")
		})
	})
}

func TestConventionsOwnerKeysOwnerNamespaceLabel(t *testing.T) {
	conv := Conventions{
		OwnerAnnotationPrefix: "example.com/owned-by-",
		OwnerLabelKey:         "example.com/owner",
		OwnerNamespaceLabel:   "example.com/owner-namespace",
	}
	obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace:   "target",
		Labels:      map[string]string{"example.com/owner-namespace": "home", "example.com/owner": "a"},
		Annotations: map[string]string{"example.com/owned-by-b": "owned"},
	}}
	require.ElementsMatch(t, []string{"home/a", "home/b"}, conv.OwnerKeys(obj),
		"owners are in the namespace the label names, not the object's")

	obj.Labels = map[string]string{"example.com/owner": "a"}
	require.ElementsMatch(t, []string{"target/a", "target/b"}, conv.OwnerKeys(obj),
		"without the label, owners are in the object's own namespace")
}

func TestConventionsOwnerLabels(t *testing.T) {
	owner := types.NamespacedName{Namespace: "home", Name: "a"}
	conv := Conventions{ManagedLabel: "example.com/managed"}
	require.Equal(t, map[string]string{"example.com/managed": "true"}, conv.OwnerLabels(owner))

	conv.OwnerLabelKey = "example.com/owner"
	conv.OwnerNamespaceLabel = "example.com/owner-namespace"
	got := conv.OwnerLabels(owner)
	require.Equal(t, map[string]string{
		"example.com/managed":         "true",
		"example.com/owner":           "a",
		"example.com/owner-namespace": "home",
	}, got)

	obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "target", Labels: got}}
	require.Equal(t, []string{owner.String()}, conv.OwnerKeys(obj), "the labels OwnerLabels writes are the ones OwnerKeys reads")
}

func TestOwnerIndexNameIncludesNamespaceLabel(t *testing.T) {
	base := Conventions{OwnerAnnotationPrefix: "p/"}
	withNS := base
	withNS.OwnerNamespaceLabel = "example.com/owner-namespace"
	require.NotEqual(t, ownerIndexName(base), ownerIndexName(withNS))
}

func TestConventionsOwnerKeysOwnerLabel(t *testing.T) {
	conv := Conventions{
		OwnerAnnotationPrefix: "authzed.com.cluster-owner/",
		OwnerLabelKey:         "authzed.com/cluster",
	}
	obj := func(annotationOwner string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace:   "ns1",
			Labels:      map[string]string{"authzed.com/cluster": "c1"},
			Annotations: map[string]string{"authzed.com.cluster-owner/" + annotationOwner: "owned"},
		}}
	}

	require.ElementsMatch(t, []string{"ns1/c1", "ns1/c2"}, conv.OwnerKeys(obj("c2")))
	require.Equal(t, []string{"ns1/c1"}, conv.OwnerKeys(obj("c1")))

	// No label present: only annotation-derived owners.
	unlabelled := obj("c2")
	unlabelled.Labels = nil
	require.Equal(t, []string{"ns1/c2"}, conv.OwnerKeys(unlabelled))
}

// With no OwnerAnnotationPrefix, ownership comes from the owner label alone:
// no annotation names an owner.
func TestConventionsOwnerKeysLabelOnly(t *testing.T) {
	conv := Conventions{OwnerLabelKey: "example.com/owner"}
	obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:        "s",
		Labels:      map[string]string{"example.com/owner": "o1"},
		Annotations: map[string]string{"example.com/component-hash": "abc"},
	}}
	require.Equal(t, []string{"/o1"}, conv.OwnerKeys(obj))
}

func TestConventionsOwnerScopeLabel(t *testing.T) {
	const scope = "authzed.com/credential-type-datastore-uri"
	conv := Conventions{
		ManagedLabel:          "authzed.com/managed",
		OwnerAnnotationPrefix: "authzed.com.cluster-owner/",
		OwnerScopeLabel:       scope,
	}
	annotated := func(labels map[string]string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace:   "ns1",
			Labels:      labels,
			Annotations: map[string]string{"authzed.com.cluster-owner/c1": "owned"},
		}}
	}

	require.Empty(t, conv.OwnerKeys(annotated(nil)))
	require.Equal(t, []string{"ns1/c1"}, conv.OwnerKeys(annotated(map[string]string{scope: ""})))
	require.Equal(t, []string{"ns1/c1"}, conv.OwnerKeys(annotated(map[string]string{scope: "true"})))

	require.Equal(t, map[string]string{
		"authzed.com/managed": "true",
		scope:                 "true",
	}, conv.ManagedLabels())

	t.Run("scope filter applies before the owner label", func(t *testing.T) {
		both := conv
		both.OwnerLabelKey = "authzed.com/cluster"
		noScope := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace:   "ns1",
			Labels:      map[string]string{"authzed.com/cluster": "c1"},
			Annotations: map[string]string{"authzed.com.cluster-owner/c2": "owned"},
		}}
		require.Empty(t, both.OwnerKeys(noScope))

		withScope := noScope.DeepCopy()
		withScope.Labels[scope] = "true"
		require.ElementsMatch(t, []string{"ns1/c1", "ns1/c2"}, both.OwnerKeys(withScope))
	})
}

func TestConventionsOwnerFieldManagerPrefix(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns1", Name: "c1"}

	conv := Conventions{FieldManager: "fm", OwnerFieldManagerPrefix: "spicedbcluster-owner-"}
	require.Equal(t, "spicedbcluster-owner-ns1-c1", conv.OwnerFieldManager(owner))

	conv = Conventions{FieldManager: "fm"}
	require.Equal(t, "fm-owner-ns1-c1", conv.OwnerFieldManager(owner))
}

func TestOwnerIndexNameDistinctPerScope(t *testing.T) {
	const prefix = "authzed.com.cluster-owner/"
	secretGVR := corev1.SchemeGroupVersion.WithResource("secrets")
	newPatch := func(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
		return applycorev1.Secret(nn.Name, nn.Namespace)
	}
	client := clientfake.NewFakeDynamicClient(newTestScheme(t))

	mk := func(scope string) *Resource[*corev1.Secret, *applycorev1.SecretApplyConfiguration] {
		return New[*corev1.Secret](Conventions{OwnerAnnotationPrefix: prefix, OwnerScopeLabel: scope}, nil, client, secretGVR, newPatch)
	}
	a, b := mk("authzed.com/a").OwnerIndex(), mk("authzed.com/b").OwnerIndex()
	require.NotEqual(t, a.Name, b.Name)

	plain := New[*corev1.Secret](Conventions{OwnerAnnotationPrefix: prefix}, nil, client, secretGVR, newPatch).OwnerIndex()
	require.Equal(t, "resource:owner:"+prefix, plain.Name)

	labelled := New[*corev1.Secret](Conventions{OwnerAnnotationPrefix: prefix, OwnerLabelKey: "authzed.com/cluster", OwnerScopeLabel: "authzed.com/a"}, nil, client, secretGVR, newPatch).OwnerIndex()
	require.Equal(t, "resource:owner:"+prefix+"|label:authzed.com/cluster|scope:authzed.com/a", labelled.Name)

	set := informers.NewSet()
	cache := set.Watch[*corev1.Secret](informers.NewCluster(client), secretGVR, informers.WithIndex(a), informers.WithIndex(b))
	defer cache.Close()
	waitForSync(t, cache)
	_, err := cache.ByIndex(a, "ns/x")
	require.NoError(t, err)
	_, err = cache.ByIndex(b, "ns/x")
	require.NoError(t, err)
}

func deleteActionOptions(t *testing.T, client any) metav1.DeleteOptions {
	t.Helper()
	actions := client.(interface{ Actions() []clienttesting.Action }).Actions()
	for _, a := range actions {
		if da, ok := a.(clienttesting.DeleteActionImpl); ok {
			return da.GetDeleteOptions()
		}
	}
	require.Fail(t, "no delete action recorded")
	return metav1.DeleteOptions{}
}

func newJobResource(t *testing.T) (*Resource[*batchv1.Job, *applybatchv1.JobApplyConfiguration], any) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, batchv1.AddToScheme(scheme))
	jobGVR := batchv1.SchemeGroupVersion.WithResource("jobs")
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "j"}}
	client := clientfake.NewFakeDynamicClient(scheme, job)
	cluster := informers.NewCluster(client)
	cache := informers.NewSet().Watch[*batchv1.Job](cluster, jobGVR)
	t.Cleanup(cache.Close)
	b := New(Conventions{FieldManager: "test-controller"}, cache, client, jobGVR,
		func(nn types.NamespacedName) *applybatchv1.JobApplyConfiguration {
			return applybatchv1.Job(nn.Name, nn.Namespace)
		})
	return b, client
}

func TestDeleteWithPropagation(t *testing.T) {
	b, client := newJobResource(t)
	nn := types.NamespacedName{Namespace: "default", Name: "j"}
	require.NoError(t, b.Delete(context.Background(), nn, WithPropagation(metav1.DeletePropagationBackground)))

	opts := deleteActionOptions(t, client)
	require.NotNil(t, opts.PropagationPolicy)
	require.Equal(t, metav1.DeletePropagationBackground, *opts.PropagationPolicy)
}

func TestDeleteDefaultOptions(t *testing.T) {
	b, client := newJobResource(t)
	nn := types.NamespacedName{Namespace: "default", Name: "j"}
	require.NoError(t, b.Delete(context.Background(), nn))

	require.Nil(t, deleteActionOptions(t, client).PropagationPolicy)
}
