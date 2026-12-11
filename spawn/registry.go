package spawn

import (
	"context"
	"sync"

	"k8s.io/apimachinery/pkg/types"
)

// Info describes one running child, for introspection and debugging (see
// Registry.Snapshot).
type Info struct {
	// Owner is the namespaced name of the object the child was started on
	// behalf of. When several Children share a Registry, more than one Info
	// can name the same Owner.
	Owner types.NamespacedName
	// Hash is the spec hash recorded for the running child -- the value
	// Ensure compares on a later pass to decide whether to restart it.
	Hash string
}

// registryEntry is a running child plus the spec hash Ensure started it
// with.
type registryEntry struct {
	child Child
	hash  string
}

// entryKey identifies one child: the *Children pointer that started it and
// the owner it runs for.
type entryKey struct {
	children any
	owner    types.NamespacedName
}

// Registry tracks the children currently running for one or more Children.
// It is an explicit value rather than a package-level global -- like
// informers.Set -- and is safe for concurrent use.
//
// Entries are keyed by the *Children pointer and the owner, so several
// Children can share one Registry without seeing each other's children.
// Sharing one lets a single StopAll stop them all. Build a Children once and
// reuse it across passes; a Children built per pass starts a new child each
// pass that Teardown can't stop.
type Registry struct {
	mu       sync.RWMutex
	entries  map[entryKey]registryEntry
	ownerMus map[entryKey]*sync.Mutex
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{
		entries:  make(map[entryKey]registryEntry),
		ownerMus: make(map[entryKey]*sync.Mutex),
	}
}

// Snapshot returns a point-in-time copy of every running child's Info.
func (r *Registry) Snapshot() []Info {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]Info, 0, len(r.entries))
	for key, e := range r.entries {
		out = append(out, Info{Owner: key.owner, Hash: e.hash})
	}
	return out
}

// StopAll stops every running child and clears the Registry, for shutting a
// controller down: children outlive the passes that start them, so nothing
// else stops them. Each child's stop is serialized with Ensure and Teardown
// for its owner.
func (r *Registry) StopAll(ctx context.Context) {
	r.mu.RLock()
	keys := make([]entryKey, 0, len(r.entries))
	for key := range r.entries {
		keys = append(keys, key)
	}
	r.mu.RUnlock()
	for _, key := range keys {
		r.withKey(key, func(o ownerOps) {
			if existing, ok := o.get(); ok {
				existing.child.Stop(ctx)
				o.remove()
			}
		})
	}
}

// get returns the entry recorded for key, if any.
func (r *Registry) get(key entryKey) (registryEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[key]
	return e, ok
}

// set records child as the running child for key, under hash.
func (r *Registry) set(key entryKey, child Child, hash string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[key] = registryEntry{child: child, hash: hash}
}

// remove deletes any entry recorded for key. A no-op if there is none.
func (r *Registry) remove(key entryKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, key)
}

// ownerOps is the handle withOwner passes to fn: get/set/remove scoped to
// the entry whose lock is already held, so a caller can compose a
// check-stop-start-record (or check-stop-remove) sequence without any risk
// of another goroutine interleaving on the same entry.
type ownerOps struct {
	r   *Registry
	key entryKey
}

// get returns the entry recorded for the owner, if any.
func (o ownerOps) get() (registryEntry, bool) {
	return o.r.get(o.key)
}

// set records child as the running child for the owner, under hash.
func (o ownerOps) set(child Child, hash string) {
	o.r.set(o.key, child, hash)
}

// remove deletes any entry recorded for the owner.
func (o ownerOps) remove() {
	o.r.remove(o.key)
}

// lockFor returns the mutex serializing operations for key, creating one
// if this is the first time key has been seen. Entries in ownerMus are
// never cleaned up on remove: the map can grow to one entry per distinct
// key ever seen, which is an acceptable tradeoff for the simplicity of not
// having to reference-count concurrent waiters before deleting a mutex out
// from under them.
func (r *Registry) lockFor(key entryKey) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.ownerMus[key]
	if !ok {
		m = &sync.Mutex{}
		r.ownerMus[key] = m
	}
	return m
}

// withOwner runs fn with exclusive access to the entry children keeps for
// owner, so the whole check-stop-start-record (Ensure) or check-stop-remove
// (Teardown) sequence for that owner happens atomically: a concurrent
// withOwner call for the same children and owner blocks until fn returns,
// while calls for other entries never contend with each other or with
// Snapshot.
func (r *Registry) withOwner(children any, owner types.NamespacedName, fn func(ownerOps)) {
	r.withKey(entryKey{children: children, owner: owner}, fn)
}

// withKey runs fn with exclusive access to key's entry (see withOwner).
func (r *Registry) withKey(key entryKey, fn func(ownerOps)) {
	m := r.lockFor(key)
	m.Lock()
	defer m.Unlock()
	fn(ownerOps{r: r, key: key})
}
