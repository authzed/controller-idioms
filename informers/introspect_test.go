package informers

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic/fake"
)

// findWatchInfo returns the WatchInfo in infos matching namespace, or nil if
// none does. It's a test helper for asserting on one of several snapshotted
// entries without depending on map iteration order.
func findWatchInfo(infos []WatchInfo, namespace string) *WatchInfo {
	for i := range infos {
		if infos[i].Namespace == namespace {
			return &infos[i]
		}
	}
	return nil
}

// TestWatchesSnapshot verifies that Set.Watches reports one WatchInfo per
// live memoized tuple, with accurate GVR/Namespace/Selector/Type/Holders,
// that Synced flips to true once the informer completes its initial sync,
// and that a tuple disappears from the snapshot once every Cache over it
// is closed.
func TestWatchesSnapshot(t *testing.T) {
	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme)
	cluster := NewCluster(client)
	set := NewSet()

	// Tuple 1: default namespace, two holders.
	h1a := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespace("default"))
	h1b := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespace("default"))

	// Tuple 2: distinct namespace, one holder.
	sel, err := labels.Parse("app=widget")
	require.NoError(t, err)
	h2 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespace("other"), WithSelector(sel))
	defer h2.Close()

	infos := set.Watches()
	require.Len(t, infos, 2, "one WatchInfo per live memoized tuple")

	info1 := findWatchInfo(infos, "default")
	require.NotNil(t, info1)
	require.Equal(t, configMapGVR, info1.GVR)
	require.Equal(t, "default", info1.Namespace)
	require.Equal(t, labels.Everything().String(), info1.Selector)
	require.Equal(t, "*v1.ConfigMap", info1.Type)
	require.Equal(t, 2, info1.Holders, "two live Caches over tuple 1")

	info2 := findWatchInfo(infos, "other")
	require.NotNil(t, info2)
	require.Equal(t, configMapGVR, info2.GVR)
	require.Equal(t, "other", info2.Namespace)
	require.Equal(t, sel.String(), info2.Selector)
	require.Equal(t, "*v1.ConfigMap", info2.Type)
	require.Equal(t, 1, info2.Holders)

	// Before waiting for sync, Synced may or may not be true yet (the
	// informer's goroutine races the snapshot); after WaitForSync it must be.
	waitForSync(t, h1a)
	waitForSync(t, h2)

	infos = set.Watches()
	info1 = findWatchInfo(infos, "default")
	require.NotNil(t, info1)
	require.True(t, info1.Synced, "Synced should be true once the informer has completed its initial sync")

	info2 = findWatchInfo(infos, "other")
	require.NotNil(t, info2)
	require.True(t, info2.Synced)

	// Closing both holders of tuple 1 must remove it from the snapshot;
	// tuple 2 (still held open by h2) must remain.
	h1a.Close()
	h1b.Close()

	infos = set.Watches()
	require.Len(t, infos, 1, "tuple 1 should be gone once its last Cache closes")
	require.Nil(t, findWatchInfo(infos, "default"))
	require.NotNil(t, findWatchInfo(infos, "other"), "tuple 2 should still be present")
}
