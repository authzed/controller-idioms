package informers

import (
	"context"
	"fmt"
	"strings"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
)

// Cache is a typed reference to a memoized, refcounted watch. Multiple
// Caches may share the same underlying informer (see Watch); each Cache
// obtained from Watch must be Closed when no longer needed so the
// underlying informer can be stopped once its last holder is gone.
//
// The *Cache[K] pointer is an ordinary value: pass it as a function
// argument, store it on a struct, and share it freely. The Cache struct
// itself must not be copied by value, as it embeds sync primitives and
// refcount state. Its read methods (List, Get) are safe for concurrent use.
// Sharing happens structurally through memoization; there is no name lookup.
type Cache[K Object] struct {
	// parts are the memoized entries this Cache reads, one per watched
	// namespace (a single part, namespace "", for all namespaces). Each
	// part's release performs whatever bookkeeping Close needs beyond
	// removing this Cache's event registrations: for a Cache obtained from
	// Watch it decrements the memoized entry's refcount (and, at zero,
	// stops the informer and removes the entry from the Set). A Cache
	// obtained from an adapter over an informer this package does not own
	// (see FromRegistry) does not participate in any Set's memoization, so
	// release is a no-op there: closing it never stops the informer.
	parts []part

	// selector is the label selector the Watch was scoped by, or nil for a
	// Cache obtained from FromRegistry, whose source's filter is unknown.
	selector labels.Selector

	// set is the Set this Cache's entry is memoized in, or nil for a Cache
	// obtained from FromRegistry, whose entry is not owned by any Set.
	// AddIndex locks set's mutex before touching entry.indexNames when set
	// is non-nil, matching the locking addMissingIndexers requires.
	set *Set

	// convert turns a store entry into K. For a Cache obtained from Watch
	// it is an identity assertion, since the store already holds typed
	// entries (see transformFunc). A Cache obtained from an adapter over
	// an untyped source (see FromRegistry) installs a converting function
	// here instead, so the read path is otherwise unchanged.
	convert func(any) (K, error)

	// closeOnce guards Close, so a Cache closed more than once decrements
	// its entries' refcounts exactly once.
	closeOnce sync.Once

	// regMu guards registrations.
	regMu sync.Mutex
	// registrations records every handler registration made through this
	// Cache, per part, so Close can remove exactly this Cache's handlers
	// from the (possibly shared) informers without disturbing other
	// Caches' handlers.
	registrations []partRegistration
}

// part is one memoized entry a Cache reads, and the namespace it watches.
type part struct {
	namespace string
	entry     *entry
	release   func()
}

// partRegistration is a handler registration on one part's informer.
type partRegistration struct {
	part int
	reg  cache.ResourceEventHandlerRegistration
}

// registrations is the registration AddEventHandler returns for a Cache over
// several namespaces: it has synced once every namespace's has.
type registrations []cache.ResourceEventHandlerRegistration

func (r registrations) HasSynced() bool {
	for _, reg := range r {
		if !reg.HasSynced() {
			return false
		}
	}
	return true
}

// HasSyncedChecker completes once every namespace's registration has.
func (r registrations) HasSyncedChecker() cache.DoneChecker {
	checkers := make([]cache.DoneChecker, len(r))
	for i, reg := range r {
		checkers[i] = reg.HasSyncedChecker()
	}
	return &allDone{checkers: checkers}
}

// allDone is a cache.DoneChecker that completes when all of checkers have.
// The goroutine that waits for them starts on the first call to Done.
type allDone struct {
	checkers []cache.DoneChecker
	once     sync.Once
	done     chan struct{}
}

func (a *allDone) Name() string {
	names := make([]string, len(a.checkers))
	for i, c := range a.checkers {
		names[i] = c.Name()
	}
	return strings.Join(names, ", ")
}

func (a *allDone) Done() <-chan struct{} {
	a.once.Do(func() {
		a.done = make(chan struct{})
		go func() {
			for _, c := range a.checkers {
				<-c.Done()
			}
			close(a.done)
		}()
	})
	return a.done
}

// partFor returns the part that holds objects in namespace.
func (c *Cache[K]) partFor(namespace string) (part, bool) {
	for _, p := range c.parts {
		if p.namespace == metav1.NamespaceAll || p.namespace == namespace {
			return p, true
		}
	}
	return part{}, false
}

// Covers reports whether obj is in this Cache's scope: in a namespace it
// watches and, for a Watch scoped WithSelector, matching that selector. A
// Cache from FromRegistry checks no selector: its source's filter is unknown.
func (c *Cache[K]) Covers(obj metav1.Object) bool {
	if _, ok := c.partFor(obj.GetNamespace()); !ok {
		return false
	}
	return c.selector == nil || c.selector.Matches(labels.Set(obj.GetLabels()))
}

// identityConvert asserts that obj is already of type K, which holds for
// any Cache whose entry was built by Watch, since the informer's
// TransformFunc converts entries to K before they reach the store.
func identityConvert[K Object](obj any) (K, error) {
	k, ok := obj.(K)
	if !ok {
		var zero K
		return zero, fmt.Errorf("informers: object of type %T is not %T", obj, zero)
	}
	return k, nil
}

// List returns the objects in the watch's store matching selector. Pass
// labels.Everything() to return all objects visible through this Cache.
//
// Note that if the watch itself was scoped with WithSelector, List only
// ever sees objects that already matched that selector; the selector
// passed here filters further, on top of that scoping.
//
// The returned objects are shared with the informer cache and must not be
// modified; deep-copy before mutating.
func (c *Cache[K]) List(selector labels.Selector) []K {
	if selector == nil {
		selector = labels.Everything()
	}

	var out []K
	for _, p := range c.parts {
		for _, item := range p.entry.informer.GetStore().List() {
			k, err := c.convert(item)
			if err != nil {
				continue
			}
			if selector.Matches(labels.Set(k.GetLabels())) {
				out = append(out, k)
			}
		}
	}
	return out
}

// Get returns the object with the given namespace and name, if present in
// the watch's store. namespace should be "" for cluster-scoped objects.
//
// The returned object is shared with the informer cache and must not be
// modified; deep-copy before mutating.
func (c *Cache[K]) Get(namespace, name string) (K, bool) {
	var zero K

	key := name
	if namespace != "" {
		key = namespace + "/" + name
	}

	p, ok := c.partFor(namespace)
	if !ok {
		return zero, false
	}
	item, exists, err := p.entry.informer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return zero, false
	}

	k, err := c.convert(item)
	if err != nil {
		return zero, false
	}
	return k, true
}

// Informer returns the underlying cache.SharedIndexInformer. Caches that
// were memoized together (see Watch) return the identical informer. A Cache
// over several namespaces has one informer per namespace, so Informer
// panics on it.
func (c *Cache[K]) Informer() cache.SharedIndexInformer {
	if len(c.parts) != 1 {
		panic("informers: Informer on a Cache over several namespaces, which has one informer per namespace")
	}
	return c.parts[0].entry.informer
}

// WaitForSync blocks until the underlying informers have completed their
// initial sync, or ctx is done. It returns whether the sync completed.
func (c *Cache[K]) WaitForSync(ctx context.Context) bool {
	synced := make([]cache.InformerSynced, 0, len(c.parts))
	for _, p := range c.parts {
		synced = append(synced, p.entry.informer.HasSynced)
	}
	return cache.WaitForCacheSync(ctx.Done(), synced...)
}

// AddEventHandler registers handler on the underlying informers. The
// registration is recorded against this Cache: when this Cache is Closed,
// handler is removed from the informers even if other Caches continue to
// share them. On a Cache over several namespaces, the returned registration
// has synced once every namespace's has.
func (c *Cache[K]) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	added := make([]partRegistration, 0, len(c.parts))
	for i, p := range c.parts {
		reg, err := p.entry.informer.AddEventHandler(handler)
		if err != nil {
			for _, r := range added {
				_ = c.parts[r.part].entry.informer.RemoveEventHandler(r.reg)
			}
			return reg, err
		}
		added = append(added, partRegistration{part: i, reg: reg})
	}

	c.regMu.Lock()
	c.registrations = append(c.registrations, added...)
	c.regMu.Unlock()

	if len(added) == 1 {
		return added[0].reg, nil
	}
	regs := make(registrations, 0, len(added))
	for _, r := range added {
		regs = append(regs, r.reg)
	}
	return regs, nil
}

// Close releases this Cache's reference to its underlying informer. Any
// event handlers registered through this Cache (see AddEventHandler) are
// removed from the informer first, so a shared informer stops delivering to
// a closed Cache's handlers while other Caches' handlers keep firing.
// Once the last Cache referencing an informer is closed, the informer
// itself is stopped.
//
// Close is idempotent: calling it more than once on the same Cache has no
// additional effect beyond the first call.
func (c *Cache[K]) Close() {
	c.closeOnce.Do(func() {
		c.regMu.Lock()
		regs := c.registrations
		c.registrations = nil
		c.regMu.Unlock()

		for _, r := range regs {
			_ = c.parts[r.part].entry.informer.RemoveEventHandler(r.reg)
		}

		for _, p := range c.parts {
			p.release()
		}
		if c.set != nil {
			c.set.untrack(c)
		}
	})
}
