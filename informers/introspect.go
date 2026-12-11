package informers

import "k8s.io/apimachinery/pkg/runtime/schema"

// WatchInfo describes a single memoized informer entry, for introspection
// and debugging.
type WatchInfo struct {
	// Cluster is the Cluster the watch is against.
	Cluster *Cluster
	// GVR is the GroupVersionResource being watched.
	GVR schema.GroupVersionResource
	// Namespace is the namespace the watch is scoped to, or "" for all
	// namespaces.
	Namespace string
	// Selector is the canonical string form of the label selector the
	// watch is scoped to.
	Selector string
	// Type is the Go type name of the objects returned by this watch.
	Type string
	// Holders is the number of live Caches referencing this watch.
	Holders int
	// Synced reports whether the underlying informer has completed its
	// initial sync.
	Synced bool
}

// Watches returns a point-in-time snapshot of every watch currently
// memoized in s: one WatchInfo per distinct (cluster, gvr, namespace,
// selector, resync, type) tuple with at least one open Cache.
//
// Caches obtained from FromRegistry never appear here: they adapt an
// informer this package does not own and are never added to a Set.
//
// The snapshot, including each entry's Synced, is taken under s's mutex,
// so it is consistent with itself but may be stale as soon as it returns.
func (s *Set) Watches() []WatchInfo {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]WatchInfo, 0, len(s.entries))
	for key, e := range s.entries {
		out = append(out, WatchInfo{
			Cluster:   key.cluster,
			GVR:       key.gvr,
			Namespace: key.namespace,
			Selector:  key.selector,
			Type:      e.typeName,
			Holders:   e.refcount,
			Synced:    e.informer.HasSynced(),
		})
	}
	return out
}
