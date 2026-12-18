package informers

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

func configMapIn(ns, name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		Namespace: ns,
		Name:      name,
		Labels:    map[string]string{"app": "widget"},
	}
}

var byApp = Index[*corev1.ConfigMap]{
	Name: "by-app",
	Fn:   func(cm *corev1.ConfigMap) []string { return []string{cm.Labels["app"]} },
}

// TestWithNamespacesReadsOnlyThoseNamespaces verifies that a Cache watching
// a set of namespaces reads as one Cache over exactly those namespaces.
func TestWithNamespacesReadsOnlyThoseNamespaces(t *testing.T) {
	client := fake.NewSimpleDynamicClient(newTestScheme(t),
		configMapIn("a", "one"), configMapIn("b", "two"), configMapIn("c", "three"))
	set := NewSet()

	c := set.Watch[*corev1.ConfigMap](NewCluster(client), configMapGVR, WithNamespaces("a", "b"), WithIndex(byApp))
	defer c.Close()
	waitForSync(t, c)

	names := func(cms []*corev1.ConfigMap) []string {
		out := make([]string, 0, len(cms))
		for _, cm := range cms {
			out = append(out, cm.Namespace+"/"+cm.Name)
		}
		return out
	}
	require.ElementsMatch(t, []string{"a/one", "b/two"}, names(c.List(labels.Everything())))

	got, ok := c.Get("b", "two")
	require.True(t, ok)
	require.Equal(t, "two", got.Name)
	_, ok = c.Get("c", "three")
	require.False(t, ok, "a namespace outside the set is not visible")

	byIdx, err := c.ByIndex(byApp, "widget")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a/one", "b/two"}, names(byIdx))
}

// TestWithNamespacesHandlerHasSyncedChecker verifies that a handler added to
// a Cache over several namespaces reports synced, through the DoneChecker,
// once every namespace's informer has delivered its initial list.
func TestWithNamespacesHandlerHasSyncedChecker(t *testing.T) {
	client := fake.NewSimpleDynamicClient(newTestScheme(t), configMapIn("a", "one"), configMapIn("b", "two"))
	set := NewSet()
	c := set.Watch[*corev1.ConfigMap](NewCluster(client), configMapGVR, WithNamespaces("a", "b"))
	defer c.Close()

	reg, err := c.AddEventHandler(cache.ResourceEventHandlerFuncs{})
	require.NoError(t, err)
	checker := reg.HasSyncedChecker()
	require.Contains(t, checker.Name(), ", ", "the name lists every namespace's checker")
	select {
	case <-checker.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the checker never completed")
	}
	require.True(t, reg.HasSynced())
}

// TestWithNamespacesSharesPerNamespaceInformers verifies that each namespace
// in the set is memoized on its own, so it shares an informer with a
// single-namespace Watch of the same tuple.
func TestWithNamespacesSharesPerNamespaceInformers(t *testing.T) {
	client := fake.NewSimpleDynamicClient(newTestScheme(t))
	cluster := NewCluster(client)
	set := NewSet()

	multi := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespaces("a", "b"))
	single := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespace("a"))
	require.Len(t, set.Watches(), 2, "one entry per namespace, shared")

	single.Close()
	require.Len(t, set.Watches(), 2, "the multi-namespace Cache still holds both")
	multi.Close()
	require.Empty(t, set.Watches())
}

// TestWithNamespacesDeliversEventsFromEveryNamespace verifies that a handler
// registered on the Cache hears every namespace in the set, and that its
// registration reports synced only once all of them have.
func TestWithNamespacesDeliversEventsFromEveryNamespace(t *testing.T) {
	client := fake.NewSimpleDynamicClient(newTestScheme(t), configMapIn("a", "one"), configMapIn("b", "two"))
	set := NewSet()
	c := set.Watch[*corev1.ConfigMap](NewCluster(client), configMapGVR, WithNamespaces("a", "b"))
	defer c.Close()

	var mu sync.Mutex
	var seen []string
	reg, err := c.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			mu.Lock()
			defer mu.Unlock()
			cm := obj.(*corev1.ConfigMap)
			seen = append(seen, cm.Namespace+"/"+cm.Name)
		},
	})
	require.NoError(t, err)
	waitForSync(t, c)
	require.Eventually(t, reg.HasSynced, 5*time.Second, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.ElementsMatch(t, []string{"a/one", "b/two"}, seen)
}

// TestWithNamespacesOfOneIsWithNamespace verifies that a set of one
// namespace is the same watch as WithNamespace, and an empty set is all
// namespaces.
func TestWithNamespacesOfOneIsWithNamespace(t *testing.T) {
	client := fake.NewSimpleDynamicClient(newTestScheme(t))
	cluster := NewCluster(client)
	set := NewSet()

	one := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespaces("a"))
	defer one.Close()
	single := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespace("a"))
	defer single.Close()
	require.Same(t, one.Informer(), single.Informer())

	none := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespaces())
	defer none.Close()
	all := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer all.Close()
	require.Same(t, none.Informer(), all.Informer())
}

// TestCovers verifies that Covers reports a Watch's scope: its namespaces
// and its selector.
func TestCovers(t *testing.T) {
	cluster := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))
	set := NewSet()

	scoped := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespaces("a", "b"),
		WithSelector(labels.SelectorFromSet(labels.Set{"app": "widget"})))
	defer scoped.Close()
	require.True(t, scoped.Covers(configMapIn("a", "one")))
	require.True(t, scoped.Covers(configMapIn("b", "two")))
	require.False(t, scoped.Covers(configMapIn("c", "three")), "outside its namespaces")
	other := configMapIn("a", "four")
	other.Labels = map[string]string{"app": "gadget"}
	require.False(t, scoped.Covers(other), "outside its selector")

	all := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer all.Close()
	require.True(t, all.Covers(configMapIn("c", "three")))
	require.True(t, all.Covers(other))
}
