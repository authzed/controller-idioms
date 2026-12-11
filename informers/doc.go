// Package informers lets controllers share informers without agreeing on a
// string key: two watches that ask for the same thing share one informer,
// and each gets a typed Cache it closes on its own.
//
// Example shows two Watch calls for the same Secrets: the Set holds one
// informer with two holders, and Get returns a *corev1.Secret with no
// conversion at the call site.
//
// # Caches instead of a name-keyed registry
//
// typed.Registry hands out informers keyed by a string the caller chooses
// (a FactoryKey plus a GVR): to share an informer, two callers have to agree
// on the same string, which means keeping that string in sync across
// packages, or centralizing it somewhere both callers can import. Get the
// string wrong — a typo, a different casing, an extra namespace qualifier —
// and callers silently stop sharing without any compile-time signal.
//
// Set.Watch instead hands out a *Cache[K] keyed by the tuple that actually
// determines whether two calls can share an informer: the Cluster, the
// GroupVersionResource, the namespace, the label selector, the resync
// period, and the Go type K itself. Two Watch calls with an identical tuple
// share a single underlying informer; a difference in any one field —
// including K — gets its own. The *Cache[K] pointer is an ordinary value:
// pass it as a function argument, store it on a struct, or share it freely.
// The Cache struct itself must not be copied by value. Sharing is
// structural rather than through string keys callers must coordinate.
//
// # Lifecycle
//
// Every Cache returned by Watch must be Closed when the caller is done with
// it. Closing a Cache:
//
//  1. Removes every event handler registered through that Cache (see
//     AddEventHandler), so a shared informer stops delivering to a closed
//     Cache's handlers while other Caches' handlers keep firing.
//  2. Decrements the refcount of the underlying memoized entry.
//  3. Stops the entry's informer, and removes the entry from its Set, only
//     when that decrement takes the refcount to zero — i.e. only once the
//     last Cache sharing that informer has been closed.
//
// Close is idempotent: calling it more than once on the same Cache has no
// additional effect beyond the first call.
//
// # Typed stores via a transform
//
// The informer behind a Cache stores objects of type K directly, not
// unstructured.Unstructured. Conversion happens once per watch event, at
// write time, through a TransformFunc installed on the informer; List, Get,
// and ByIndex then read from the store with a plain type assertion rather
// than converting on every read.
//
// # Declared indexes
//
// WithIndex adds a named Index[K] to a watch's informer, queryable
// afterward through Cache.ByIndex (ExampleIndex). If the Watch call creates
// a new memoized entry, the index is built in at construction time; if it
// shares an existing entry instead, the index is added to that entry's
// already-running informer. AddIndex adds an index to a Cache's informer
// the same way, after construction. An index name identifies a stable
// definition: if the informer already carries an index under that name, a
// later WithIndex or AddIndex call with that name is a silent no-op, even
// if its Fn differs.
//
// # Namespaces and selectors
//
// WithNamespaces reads as one Cache over several namespaces, backed by one
// memoized informer per namespace (ExampleWithNamespaces). Cache.Covers
// reports whether an object falls inside a Cache's namespaces and selector,
// for code that must decide whether a Cache can answer for an object
// (ExampleCache_Covers).
//
// # Scopes
//
// A controller that starts child controllers in the same process gives
// each child parent.Scope(): a Set that shares the parent's informers and
// records the Caches the child opens. A child's Watch with the same tuple as
// one of the parent's reuses that informer, so running a child adds no list
// or watch for kinds the parent already watches. When the child stops, it
// calls Close on its scope: that closes the child's Caches, removing the
// handlers the child registered, while the parent's informers and handlers
// keep running (ExampleSet_Scope). The same child code given a fresh
// NewSet, as it would get running in a process of its own, opens its own
// informers instead.
//
// # Moving from typed.Registry
//
// FromRegistry reads an informer a v1 typed.Registry already runs as a
// *Cache[K], so code can use the Cache API before its controller moves its
// informers to a Set (ExampleFromRegistry). The registry keeps owning the
// informer: the Cache is not added to any Set, and closing it removes only
// its own event handlers. Its store holds unstructured objects, so the Cache
// converts to K on each read rather than once per event.
//
// # Introspection
//
// Set.Watches returns a point-in-time snapshot of every watch currently
// memoized in a Set — one WatchInfo per distinct (cluster, gvr, namespace,
// selector, resync, type) tuple with at least one open Cache, including
// its holder count and whether its informer has completed its initial
// sync. It's meant for debugging and metrics, not for controlling program
// behavior.
//
// WithInformerWrapper decorates each informer a Set creates, once, before
// it starts; it is the hook for instrumenting every informer in a program
// (ExampleWithInformerWrapper).
package informers
