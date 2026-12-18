package informers

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/typed"
)

// TestFromRegistry verifies that FromRegistry wraps an existing
// typed.Registry informer (which stores unstructured objects) as a
// Cache[K] whose Get/List convert on read, that Close on the returned
// Cache removes only its own event registrations without stopping the
// registry's informer, and that an unknown key produces the registry's
// error.
func TestFromRegistry(t *testing.T) {
	cm := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "my-config",
		Labels:    map[string]string{"app": "widget"},
		Data:      map[string]string{"key": "value"},
	}

	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme, cm)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	registry := typed.NewRegistry()
	factoryKey := typed.NewFactoryKey("test-controller", "test-cluster", "configmaps")
	factory := registry.MustNewFilteredDynamicSharedInformerFactory(
		factoryKey,
		client,
		0,
		metav1.NamespaceAll,
		nil,
	)
	// Wiring an informer through the factory before Start, mirroring the
	// typed package's own tests.
	factory.ForResource(configMapGVR)
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	key := typed.NewRegistryKey(factoryKey, configMapGVR)

	adapter, err := FromRegistry[*corev1.ConfigMap](registry, key)
	require.NoError(t, err)

	// The registry's underlying store holds *unstructured.Unstructured, not
	// *corev1.ConfigMap: prove the Cache nonetheless converts on read.
	storeItems := adapter.Informer().GetStore().List()
	require.Len(t, storeItems, 1)
	_, isTyped := storeItems[0].(*corev1.ConfigMap)
	require.False(t, isTyped, "registry informer store should hold unstructured objects, not K")

	got, ok := adapter.Get("default", "my-config")
	require.True(t, ok)
	require.Equal(t, "my-config", got.GetName())
	require.Equal(t, "widget", got.GetLabels()["app"])
	require.Equal(t, "value", got.Data["key"])

	list := adapter.List(nil)
	require.Len(t, list, 1)
	require.Equal(t, "my-config", list[0].GetName())

	// Close must remove only this Cache's own event registrations, and
	// must never stop the registry's informer: prove liveness behaviorally
	// by creating a second object and observing it arrive after Close.
	adapter.Close()

	cm2 := &corev1.ConfigMap{
		Namespace: "default", Name: "second",
	}
	_, err = client.Resource(configMapGVR).Namespace("default").Create(
		t.Context(), toUnstructured(t, cm2), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, ok := adapter.Get("default", "second")
		return ok
	}, 5*time.Second, 10*time.Millisecond, "registry informer must keep running after the adapter Cache is closed")

	// Close must be safe to call again (idempotent), and must not panic by
	// reaching into a nonexistent Set.
	require.NotPanics(t, func() { adapter.Close() })

	// An unknown key returns the registry's own error.
	badKey := typed.NewRegistryKey(typed.NewFactoryKey("other", "other", "other"), configMapGVR)
	_, err = FromRegistry[*corev1.ConfigMap](registry, badKey)
	require.Error(t, err)
}

// TestFromRegistryEventHandlerDeregistration verifies that Close on an
// adapter Cache removes exactly that Cache's event registrations, leaving
// other consumers of the same (shared, registry-owned) informer unaffected
// — the same contract Close carries for a Cache from Watch.
func TestFromRegistryEventHandlerDeregistration(t *testing.T) {
	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	registry := typed.NewRegistry()
	factoryKey := typed.NewFactoryKey("test-controller", "test-cluster", "configmaps")
	factory := registry.MustNewFilteredDynamicSharedInformerFactory(
		factoryKey,
		client,
		0,
		metav1.NamespaceAll,
		nil,
	)
	factory.ForResource(configMapGVR)
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	key := typed.NewRegistryKey(factoryKey, configMapGVR)

	adapter, err := FromRegistry[*corev1.ConfigMap](registry, key)
	require.NoError(t, err)
	defer adapter.Close()

	var count atomic.Int32
	_, err = adapter.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { count.Add(1) },
	})
	require.NoError(t, err)

	cm := &corev1.ConfigMap{
		Namespace: "default", Name: "first",
	}
	_, err = client.Resource(configMapGVR).Namespace("default").Create(
		t.Context(), toUnstructured(t, cm), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool { return count.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	adapter.Close()

	cm2 := &corev1.ConfigMap{
		Namespace: "default", Name: "second",
	}
	_, err = client.Resource(configMapGVR).Namespace("default").Create(
		t.Context(), toUnstructured(t, cm2), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Never(t, func() bool { return count.Load() > 1 }, 500*time.Millisecond, 25*time.Millisecond,
		"event handler should have been deregistered by Close")
}
