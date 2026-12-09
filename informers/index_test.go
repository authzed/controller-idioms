package informers

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/dynamic/fake"
)

// byOwnerIndex indexes ConfigMaps by their "owner" annotation.
var byOwnerIndex = Index[*corev1.ConfigMap]{
	Name: "by-owner",
	Fn: func(cm *corev1.ConfigMap) []string {
		owner, ok := cm.Annotations["owner"]
		if !ok {
			return nil
		}
		return []string{owner}
	},
}

// TestIndexRoundTrip verifies that WithIndex installs a named index on a
// freshly-created informer and that Cache.ByIndex returns exactly the
// typed objects whose Index.Fn produced the queried value.
func TestIndexRoundTrip(t *testing.T) {
	teamA1 := &corev1.ConfigMap{
		Namespace:   "default",
		Name:        "team-a-1",
		Annotations: map[string]string{"owner": "team-a"},
	}
	teamA2 := &corev1.ConfigMap{
		Namespace:   "default",
		Name:        "team-a-2",
		Annotations: map[string]string{"owner": "team-a"},
	}
	teamB := &corev1.ConfigMap{
		Namespace:   "default",
		Name:        "team-b-1",
		Annotations: map[string]string{"owner": "team-b"},
	}
	noOwner := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "no-owner",
	}

	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme, teamA1, teamA2, teamB, noOwner)
	cluster := NewCluster(client)
	set := NewSet()

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithIndex(byOwnerIndex))
	defer cache.Close()

	waitForSync(t, cache)

	got, err := cache.ByIndex(byOwnerIndex, "team-a")
	require.NoError(t, err)
	names := make([]string, 0, len(got))
	for _, cm := range got {
		names = append(names, cm.GetName())
	}
	require.ElementsMatch(t, []string{"team-a-1", "team-a-2"}, names)

	got, err = cache.ByIndex(byOwnerIndex, "team-b")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "team-b-1", got[0].GetName())

	got, err = cache.ByIndex(byOwnerIndex, "team-c")
	require.NoError(t, err)
	require.Empty(t, got)
}

// TestIndexSharedEntry verifies the shared-entry semantics documented on
// WithIndex: a second Watch call against the same memoized entry that
// supplies a NEW index name gets that index added to the already-running
// informer via AddIndexers, and both Caches can query it; a third Watch
// call that repeats an EXISTING index name is a silent no-op rather than an
// error.
func TestIndexSharedEntry(t *testing.T) {
	cm := &corev1.ConfigMap{
		Namespace: "default",
		Name:      "cm",
		Annotations: map[string]string{
			"owner": "team-a",
		},
		Labels: map[string]string{
			"team": "widgets",
		},
	}

	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme, cm)
	cluster := NewCluster(client)
	set := NewSet()

	byTeamIndex := Index[*corev1.ConfigMap]{
		Name: "by-team",
		Fn: func(cm *corev1.ConfigMap) []string {
			return []string{cm.GetLabels()["team"]}
		},
	}

	h1 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithIndex(byOwnerIndex))
	defer h1.Close()
	waitForSync(t, h1)

	// h2 shares h1's entry (identical memo tuple) but adds a new index name
	// to the already-running informer.
	h2 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithIndex(byTeamIndex))
	defer h2.Close()
	require.Same(t, h1.Informer(), h2.Informer(), "identical Watch calls should share an informer")

	// The new index works via either cache, and the pre-existing item was
	// retroactively indexed.
	byOwner, err := h1.ByIndex(byOwnerIndex, "team-a")
	require.NoError(t, err)
	require.Len(t, byOwner, 1)
	require.Equal(t, "cm", byOwner[0].GetName())

	byTeam, err := h2.ByIndex(byTeamIndex, "widgets")
	require.NoError(t, err)
	require.Len(t, byTeam, 1)
	require.Equal(t, "cm", byTeam[0].GetName())

	byTeamFromH1, err := h1.ByIndex(byTeamIndex, "widgets")
	require.NoError(t, err)
	require.Len(t, byTeamFromH1, 1, "index added via a shared entry should be visible on every Cache over that entry")

	// h3 repeats the existing "by-owner" name with a different Fn: this
	// must be a silent no-op, not an error or panic, and the original Fn
	// keeps winning.
	redefinedOwnerIndex := Index[*corev1.ConfigMap]{
		Name: "by-owner",
		Fn: func(*corev1.ConfigMap) []string {
			return []string{"redefined"}
		},
	}
	h3 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithIndex(redefinedOwnerIndex))
	defer h3.Close()
	require.Same(t, h1.Informer(), h3.Informer())

	byOwnerAfterRedefine, err := h3.ByIndex(byOwnerIndex, "team-a")
	require.NoError(t, err)
	require.Len(t, byOwnerAfterRedefine, 1, "repeating an existing index name must not replace the original Fn")

	redefined, err := h3.ByIndex(redefinedOwnerIndex, "redefined")
	require.NoError(t, err)
	require.Empty(t, redefined, "the redefined Fn must never have run")
}

// TestAddIndexPostConstruction verifies that AddIndex installs a named
// index on a Cache's already-running informer, retroactively indexing
// existing store contents, and that ByIndex can query it afterward.
func TestAddIndexPostConstruction(t *testing.T) {
	cm := &corev1.ConfigMap{
		Namespace:   "default",
		Name:        "cm",
		Annotations: map[string]string{"owner": "team-a"},
	}

	scheme := newTestScheme(t)
	client := fake.NewSimpleDynamicClient(scheme, cm)
	cluster := NewCluster(client)
	set := NewSet()

	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer cache.Close()
	waitForSync(t, cache)

	require.NoError(t, cache.AddIndex(byOwnerIndex))

	got, err := cache.ByIndex(byOwnerIndex, "team-a")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "cm", got[0].GetName())

	// Adding the same name again is a silent no-op, not an error.
	require.NoError(t, cache.AddIndex(byOwnerIndex))
}
