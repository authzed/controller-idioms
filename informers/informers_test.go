package informers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

var configMapGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func waitForSync(t *testing.T, h interface{ WaitForSync(context.Context) bool }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, h.WaitForSync(ctx), "informer did not sync in time")
}

// TestWatchTypedCache verifies that Watch produces a Cache whose Get/List
// return typed objects, and that the underlying informer store holds
// TYPED objects directly (not unstructured.Unstructured), proving the
// SetTransform-based conversion happens on write, not on read.
func TestWatchTypedCache(t *testing.T) {
	cm := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "my-config",
		Labels: map[string]string{
			"app": "widget",
		},
		Data: map[string]string{"key": "value"},
	}

	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme, cm)
	cluster := NewCluster(client)
	set := NewSet()

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer cache.Close()

	waitForSync(t, cache)

	got, ok := cache.Get("default", "my-config")
	require.True(t, ok)
	require.Equal(t, "my-config", got.GetName())
	require.Equal(t, "widget", got.GetLabels()["app"])
	require.Equal(t, "value", got.Data["key"])

	list := cache.List(labels.Everything())
	require.Len(t, list, 1)
	require.Equal(t, "my-config", list[0].GetName())

	// Prove the store itself holds *corev1.ConfigMap, not unstructured.
	storeItems := cache.Informer().GetStore().List()
	require.Len(t, storeItems, 1)
	typedItem, ok := storeItems[0].(*corev1.ConfigMap)
	require.True(t, ok, "store item was %T, want *corev1.ConfigMap", storeItems[0])
	require.Equal(t, "my-config", typedItem.Name)
}

// TestWatchMemoization verifies that Watch calls sharing the same
// (cluster, gvr, namespace, selector, resync, type) tuple share a single
// underlying informer, and that differing in any component of the tuple
// produces a distinct informer.
func TestWatchMemoization(t *testing.T) {
	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme)
	cluster := NewCluster(client)
	otherCluster := NewCluster(fake.NewSimpleDynamicClient(scheme))
	set := NewSet()

	h1 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer h1.Close()
	h2 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer h2.Close()
	require.Same(t, h1.Informer(), h2.Informer(), "identical Watch calls should share an informer")

	hNamespace := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespace("other-ns"))
	defer hNamespace.Close()
	require.NotSame(t, h1.Informer(), hNamespace.Informer(), "differing namespace should produce a distinct informer")

	sel, err := labels.Parse("app=widget")
	require.NoError(t, err)
	hSelector := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithSelector(sel))
	defer hSelector.Close()
	require.NotSame(t, h1.Informer(), hSelector.Informer(), "differing selector should produce a distinct informer")

	hCluster := set.Watch[*corev1.ConfigMap](otherCluster, configMapGVR)
	defer hCluster.Close()
	require.NotSame(t, h1.Informer(), hCluster.Informer(), "differing cluster should produce a distinct informer")

	hType := set.Watch[*corev1.Secret](cluster, configMapGVR)
	defer hType.Close()
	require.NotSame(t, h1.Informer(), hType.Informer(), "differing type should produce a distinct informer")
}

// TestWatchSelectorScoping verifies that WithSelector scopes the objects
// visible through the resulting Cache to those matching the selector.
func TestWatchSelectorScoping(t *testing.T) {
	matching := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "matching",
		Labels:    map[string]string{"app": "widget"},
	}
	nonMatching := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "non-matching",
		Labels:    map[string]string{"app": "other"},
	}

	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme, matching, nonMatching)
	cluster := NewCluster(client)
	set := NewSet()

	sel, err := labels.Parse("app=widget")
	require.NoError(t, err)

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithSelector(sel))
	defer cache.Close()

	waitForSync(t, cache)

	list := cache.List(labels.Everything())
	names := make([]string, 0, len(list))
	for _, cm := range list {
		names = append(names, cm.GetName())
	}
	require.ElementsMatch(t, []string{"matching"}, names,
		"selector passed to Watch should scope the store contents to matching objects")

	_, ok := cache.Get("default", "non-matching")
	require.False(t, ok, "non-matching object should not be visible through a selector-scoped Cache")
}
