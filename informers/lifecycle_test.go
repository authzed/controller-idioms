package informers

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

// toUnstructured converts a typed ConfigMap into the *unstructured.Unstructured
// form the fake dynamic client's Create method expects.
func toUnstructured(t *testing.T, cm *corev1.ConfigMap) *unstructured.Unstructured {
	t.Helper()
	cm = cm.DeepCopy()
	cm.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	require.NoError(t, err)
	return &unstructured.Unstructured{Object: m}
}

// TestCloseRefcounting verifies that an entry's underlying informer stays
// alive as long as any Cache referencing it remains open, stops once the
// last one closes, and that a subsequent Watch call for the same tuple
// builds a fresh informer rather than resurrecting the old one.
func TestCloseRefcounting(t *testing.T) {
	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme)
	cluster := NewCluster(client)
	set := NewSet()

	h1 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	h2 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	require.Same(t, h1.Informer(), h2.Informer())

	waitForSync(t, h1)

	// Closing h1 alone must not stop the shared informer: h2 still holds a
	// reference. Prove liveness behaviorally by creating an object through
	// the fake client and observing it arrive via h2.
	h1.Close()

	cm1 := &corev1.ConfigMap{
		Namespace: "default", Name: "after-h1-close",
	}
	_, err := client.Resource(configMapGVR).Namespace("default").Create(
		t.Context(), toUnstructured(t, cm1), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, ok := h2.Get("default", "after-h1-close")
		return ok
	}, 5*time.Second, 10*time.Millisecond, "informer should still be running while h2 holds it open")

	// Closing h2, the last holder, must stop the informer. A new object
	// created afterward should never arrive.
	h2.Close()

	cm2 := &corev1.ConfigMap{
		Namespace: "default", Name: "after-h2-close",
	}
	_, err = client.Resource(configMapGVR).Namespace("default").Create(
		t.Context(), toUnstructured(t, cm2), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Never(t, func() bool {
		_, ok := h2.Get("default", "after-h2-close")
		return ok
	}, 500*time.Millisecond, 25*time.Millisecond, "informer should be stopped once its last holder closes")

	// A third Watch call for the same tuple must build a fresh informer,
	// since the memoized entry was removed when the refcount hit zero.
	h3 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer h3.Close()
	require.NotSame(t, h1.Informer(), h3.Informer(), "a new Watch after the entry was torn down should produce a fresh informer")
}

// TestCloseDeregistersHandlers verifies that Close removes only the event
// handlers registered through the closed Cache, leaving handlers
// registered through other Caches sharing the same informer intact.
func TestCloseDeregistersHandlers(t *testing.T) {
	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme)
	cluster := NewCluster(client)
	set := NewSet()

	a := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	b := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer b.Close()

	waitForSync(t, a)

	var aCount, bCount atomic.Int32

	regA, err := a.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { aCount.Add(1) },
	})
	require.NoError(t, err)
	require.NotNil(t, regA)

	_, err = b.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { bCount.Add(1) },
	})
	require.NoError(t, err)

	cm1 := &corev1.ConfigMap{
		Namespace: "default", Name: "first",
	}
	_, err = client.Resource(configMapGVR).Namespace("default").Create(
		t.Context(), toUnstructured(t, cm1), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return aCount.Load() == 1 && bCount.Load() == 1
	}, 5*time.Second, 10*time.Millisecond, "both handlers should observe the first create")

	// Close A: its handler must be removed from the (shared) informer, but
	// the informer itself must keep running since B still holds it open.
	a.Close()

	cm2 := &corev1.ConfigMap{
		Namespace: "default", Name: "second",
	}
	_, err = client.Resource(configMapGVR).Namespace("default").Create(
		t.Context(), toUnstructured(t, cm2), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return bCount.Load() == 2
	}, 5*time.Second, 10*time.Millisecond, "B's handler should keep firing after A closes")

	require.Never(t, func() bool {
		return aCount.Load() > 1
	}, 500*time.Millisecond, 25*time.Millisecond, "A's handler should have been deregistered by Close")
}

// TestCloseIdempotent verifies that calling Close more than once on the same
// Cache does not panic and decrements the entry's refcount only once.
func TestCloseIdempotent(t *testing.T) {
	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme)
	cluster := NewCluster(client)
	set := NewSet()

	h1 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	h2 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer h2.Close()

	waitForSync(t, h1)

	require.NotPanics(t, func() {
		h1.Close()
		h1.Close()
		h1.Close()
	}, "closing a Cache more than once must not panic")

	// If Close had double-decremented, the refcount would have gone from 2
	// to -1, tearing down the entry despite h2 still being open. Prove the
	// informer is still alive behaviorally through h2.
	cm := &corev1.ConfigMap{
		Namespace: "default", Name: "still-alive",
	}
	_, err := client.Resource(configMapGVR).Namespace("default").Create(
		t.Context(), toUnstructured(t, cm), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, ok := h2.Get("default", "still-alive")
		return ok
	}, 5*time.Second, 10*time.Millisecond, "repeated Close on h1 must not have torn down the entry h2 still holds")
}
