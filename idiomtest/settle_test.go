package idiomtest_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/controller-idioms/idiomtest"
	"github.com/authzed/controller-idioms/informers"
)

func TestSettleCaches(t *testing.T) {
	seed := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "test"}}
	f := idiomtest.New(t, idiomtest.WithObjects(seed))
	cache := f.Cache[*corev1.ConfigMap](configMapGVR)

	_, err := f.Client().Resource(configMapGVR).Namespace("test").Patch(context.Background(), "cm",
		types.MergePatchType, []byte(`{"data":{"k":"v"}}`), metav1.PatchOptions{})
	require.NoError(t, err)

	require.True(t, f.SettleCaches(time.Second))
	got, ok := cache.Get("test", "cm")
	require.True(t, ok)
	require.Equal(t, "v", got.Data["k"])
}

// TestSettleCachesWaitsForAdds verifies that a live object a Cache covers
// but has not received keeps the caches unsettled: a pass run over them
// would not see the object. The Cache is closed so the add never arrives.
func TestSettleCachesWaitsForAdds(t *testing.T) {
	f := idiomtest.New(t)
	cache := f.Cache[*corev1.ConfigMap](configMapGVR)
	cache.Close()

	_, err := f.Client().Resource(configMapGVR).Namespace("test").Create(context.Background(),
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "cm", "namespace": "test"},
		}}, metav1.CreateOptions{})
	require.NoError(t, err)

	require.False(t, f.SettleCaches(50*time.Millisecond))
}

// TestSettleCachesIgnoresOutOfScope verifies that a live object outside a
// Cache's namespace or selector does not keep it unsettled.
func TestSettleCachesIgnoresOutOfScope(t *testing.T) {
	f := idiomtest.New(t,
		idiomtest.WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere", Namespace: "other"}}))
	f.Cache[*corev1.ConfigMap](configMapGVR, informers.WithNamespace("test"))

	require.True(t, f.SettleCaches(time.Second))
}
