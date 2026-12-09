package informers

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// countingHandler counts the add events it receives.
func countingHandler(n *atomic.Int32) cache.ResourceEventHandler {
	return cache.ResourceEventHandlerFuncs{AddFunc: func(any) { n.Add(1) }}
}

func createConfigMap(t *testing.T, client *fake.FakeDynamicClient, name string) {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
	_, err := client.Resource(configMapGVR).Namespace("default").Create(t.Context(), toUnstructured(t, cm), metav1.CreateOptions{})
	require.NoError(t, err)
}

func TestScopeSharesParentInformer(t *testing.T) {
	cluster := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))
	set := NewSet()
	parent := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer parent.Close()

	scope := set.Scope()
	defer scope.Close()
	child := scope.Watch[*corev1.ConfigMap](cluster, configMapGVR)

	require.Same(t, parent.Informer(), child.Informer())
	watches := set.Watches()
	require.Len(t, watches, 1)
	require.Equal(t, 2, watches[0].Holders)
}

func TestScopeCloseRemovesOnlyItsHandlers(t *testing.T) {
	client := fake.NewSimpleDynamicClient(newTestScheme(t))
	cluster := NewCluster(client)
	set := NewSet()
	parent := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer parent.Close()
	var parentAdds, childAdds atomic.Int32
	_, err := parent.AddEventHandler(countingHandler(&parentAdds))
	require.NoError(t, err)

	scope := set.Scope()
	child := scope.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	_, err = child.AddEventHandler(countingHandler(&childAdds))
	require.NoError(t, err)
	waitForSync(t, parent)

	scope.Close()
	createConfigMap(t, client, "after-scope-close")

	require.Eventually(t, func() bool { return parentAdds.Load() == 1 }, 5*time.Second, 10*time.Millisecond, "the parent's handler keeps firing")
	require.Never(t, func() bool { return childAdds.Load() > 0 }, 300*time.Millisecond, 10*time.Millisecond, "a closed scope's handler must not fire")
	watches := set.Watches()
	require.Len(t, watches, 1)
	require.Equal(t, 1, watches[0].Holders)
}

func TestScopeCloseBeforeSync(t *testing.T) {
	client := fake.NewSimpleDynamicClient(newTestScheme(t))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		<-release
		return false, nil, nil
	})
	set := NewSet()
	scope := set.Scope()
	scope.Watch[*corev1.ConfigMap](NewCluster(client), configMapGVR)
	require.Len(t, set.Watches(), 1)

	scope.Close()
	require.Empty(t, set.Watches(), "closing the only holder removes the entry even before it syncs")
}

func TestScopeCloseIdempotent(t *testing.T) {
	cluster := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))
	set := NewSet()
	parent := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer parent.Close()
	scope := set.Scope()
	scope.Watch[*corev1.ConfigMap](cluster, configMapGVR)

	scope.Close()
	scope.Close()
	watches := set.Watches()
	require.Len(t, watches, 1)
	require.Equal(t, 1, watches[0].Holders, "a second Close must not release again")
}

func TestScopeWatchAfterCloseIsClosed(t *testing.T) {
	cluster := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))
	set := NewSet()
	scope := set.Scope()
	scope.Close()
	scope.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	require.Empty(t, set.Watches(), "a Watch on a closed Set holds nothing open")
}

// A long-lived Set that opens and closes Caches over time must not keep the
// closed ones, and with them their informers' stores.
func TestClosedCachesLeaveTheSet(t *testing.T) {
	cluster := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))
	set := NewSet()
	for range 50 {
		set.Watch[*corev1.ConfigMap](cluster, configMapGVR).Close()
	}
	set.scopeMu.Lock()
	defer set.scopeMu.Unlock()
	require.Empty(t, set.closers)
}

func TestWatchInfoNamesCluster(t *testing.T) {
	a := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))
	b := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))
	set := NewSet()
	defer set.Close()
	set.Watch[*corev1.ConfigMap](a, configMapGVR)
	set.Watch[*corev1.ConfigMap](b, configMapGVR)

	clusters := map[*Cluster]int{}
	for _, w := range set.Watches() {
		clusters[w.Cluster]++
	}
	require.Equal(t, map[*Cluster]int{a: 1, b: 1}, clusters)
}
