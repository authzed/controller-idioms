package informers

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/typed"
)

// Object is any standard kube object: something with both runtime type
// metadata and kube object metadata. It mirrors the shape of
// component.KubeObject without importing that package.
type Object interface {
	runtime.Object
	metav1.Object
}

// Cluster identifies a kube apiserver connection. Watch calls that share a
// Cluster (and are otherwise identical) share an informer; Watch calls
// against different Clusters never do, even if they happen to point at the
// same apiserver, since Cluster identity is by pointer.
type Cluster struct {
	client dynamic.Interface
}

// NewCluster wraps a dynamic.Interface as a Cluster for use with Watch.
func NewCluster(client dynamic.Interface) *Cluster {
	return &Cluster{client: client}
}

// Client returns the dynamic client underlying this Cluster.
func (c *Cluster) Client() dynamic.Interface {
	return c.client
}

// Set is a collection of memoized, refcounted watch entries. All Watch
// calls sharing a Set are eligible to share informers; a program typically
// has one Set per logical "pool" of watches (often just one, globally).
//
// A Set made by Scope shares its parent's informers and records the Caches
// opened through it, so Close can release exactly those.
//
// Set is safe for concurrent use.
type Set struct {
	*setCore

	// scopeMu guards closers and closed.
	scopeMu sync.Mutex
	// closers closes each Cache opened through this Set that is still open,
	// keyed by the Cache; a Cache's Close removes its own entry.
	closers map[any]func()
	closed  bool
}

// setCore is the memoized state a Set shares with every scope made from it.
type setCore struct {
	mu      sync.Mutex
	entries map[memoKey]*entry
	wrapper InformerWrapper
}

// InformerWrapper decorates the informer built for a memoized entry. It is
// called once per entry, after the transform is installed and before the
// informer is started; the informer it returns is the one the entry stores,
// runs, and routes Cache.AddEventHandler through. client is the Cluster's
// client, which tells a wrapper which cluster the informer watches; namespace
// is "" for all namespaces; selector is labels.Everything() when the watch set
// none.
type InformerWrapper func(client dynamic.Interface, gvr schema.GroupVersionResource, namespace string, selector labels.Selector, informer cache.SharedIndexInformer) cache.SharedIndexInformer

// SetOption configures a Set.
type SetOption func(*Set)

// WithInformerWrapper installs w to wrap every informer the Set creates.
func WithInformerWrapper(w InformerWrapper) SetOption {
	return func(s *Set) { s.wrapper = w }
}

// NewSet returns a new, empty Set.
func NewSet(opts ...SetOption) *Set {
	s := &Set{setCore: &setCore{
		entries: make(map[memoKey]*entry),
	}}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Scope returns a Set that shares s's informers: a Watch through it with the
// same tuple as a Watch through s, or through any other scope of s, reuses
// that informer. The scope records every Cache opened through it, and its
// Close releases exactly those, leaving other holders' informers and
// handlers in place. A child controller takes a scope of its parent's Set,
// watches through it, and closes it when it stops.
func (s *Set) Scope() *Set {
	return &Set{setCore: s.setCore}
}

// Close closes every Cache opened through s that is still open. It is
// idempotent. Caches opened through s's parent or another scope are not
// affected. A Watch through s after Close returns a Cache that is already
// closed.
func (s *Set) Close() {
	s.scopeMu.Lock()
	s.closed = true
	closers := s.closers
	s.closers = nil
	s.scopeMu.Unlock()
	for _, closeCache := range closers {
		closeCache()
	}
}

// track records closeCache under key for Close, or reports false if s is
// already closed.
func (s *Set) track(key any, closeCache func()) bool {
	s.scopeMu.Lock()
	defer s.scopeMu.Unlock()
	if s.closed {
		return false
	}
	if s.closers == nil {
		s.closers = make(map[any]func())
	}
	s.closers[key] = closeCache
	return true
}

// untrack forgets the Cache recorded under key, once it has closed.
func (s *Set) untrack(key any) {
	s.scopeMu.Lock()
	defer s.scopeMu.Unlock()
	delete(s.closers, key)
}

// release decrements the refcount for the entry identified by key and, if
// it reaches zero, stops the entry's informer and removes it from the Set.
// This is the single seam Cache.Close routes through; later hardening
// (idempotence, event-handler deregistration) happens in the caller before
// release is invoked, not here.
func (s *Set) release(key memoKey) {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.entries[key]
	if !ok {
		return
	}
	e.refcount--
	if e.refcount <= 0 {
		close(e.stopCh)
		delete(s.entries, key)
	}
}

// memoKey is the tuple that determines whether two Watch calls share an
// informer. Two calls differing in any field get separate informers.
type memoKey struct {
	cluster   *Cluster
	gvr       schema.GroupVersionResource
	namespace string
	selector  string // canonical sel.String()
	resync    time.Duration
	typ       reflect.Type // of K
}

// entry is a single memoized informer, shared by every Cache that maps to
// the same memoKey.
type entry struct {
	informer cache.SharedIndexInformer
	stopCh   chan struct{}

	// refcount is the number of live Caches referencing this entry.
	// Guarded by the owning Set's mutex.
	refcount int

	// typeName is the Go type name of the objects stored by this entry,
	// used for WatchInfo.
	typeName string

	// indexNames records which named indexers have been applied to the
	// informer, so a later WithIndex call with the same entry can skip
	// indexers that are already present instead of erroring. Guarded by the
	// owning Set's mutex, like refcount.
	indexNames map[string]struct{}
}

// Option configures a Watch call.
type Option func(*watchOptions)

// watchOptions accumulates the effect of a Watch call's Options.
type watchOptions struct {
	// namespaces is the set of namespaces watched; empty means all.
	namespaces []string
	selector   labels.Selector
	resync     time.Duration
	// indexers is populated by WithIndex; applied to the informer (or, for
	// an already-existing memoized entry, added via AddIndexers) when the
	// informer is built.
	indexers map[string]cache.IndexFunc
}

// WithNamespace scopes the watch to a single namespace. Without it, the
// watch covers all namespaces.
func WithNamespace(namespace string) Option {
	return WithNamespaces(namespace)
}

// WithNamespaces scopes the watch to a set of namespaces. The Cache reads as
// one Cache over all of them, backed by one informer per namespace, each
// memoized on its own: a namespace in the set shares its informer with any
// other Watch of the same tuple for that namespace. An empty set, or one
// containing "", watches all namespaces.
func WithNamespaces(namespaces ...string) Option {
	return func(o *watchOptions) {
		o.namespaces = nil
		for _, ns := range namespaces {
			if ns == "" {
				o.namespaces = nil
				return
			}
			if !slices.Contains(o.namespaces, ns) {
				o.namespaces = append(o.namespaces, ns)
			}
		}
	}
}

// WithSelector scopes the watch to objects matching the given label
// selector.
func WithSelector(selector labels.Selector) Option {
	return func(o *watchOptions) {
		o.selector = selector
	}
}

// WithResync sets the informer's resync period. Without it, the informer
// never resyncs.
func WithResync(resync time.Duration) Option {
	return func(o *watchOptions) {
		o.resync = resync
	}
}

// Watch returns a Cache[K] for the GroupVersionResource gvr, scoped by
// opts. If a prior Watch call against s specified an identical (cluster,
// gvr, namespace, selector, resync, K) tuple, the returned Cache shares
// that call's underlying informer; otherwise a new informer is created and
// started. Under WithNamespaces, each namespace in the set is its own tuple,
// memoized and shared on its own.
//
// The informer stores TYPED objects of type K: entries are converted from
// unstructured.Unstructured to K as they're written into the store, via a
// SetTransform installed when the informer is created.
func (s *Set) Watch[K Object](c *Cluster, gvr schema.GroupVersionResource, opts ...Option) *Cache[K] {
	options := &watchOptions{
		selector: labels.Everything(),
		indexers: map[string]cache.IndexFunc{},
	}
	for _, opt := range opts {
		opt(options)
	}
	if options.selector == nil {
		options.selector = labels.Everything()
	}

	namespaces := options.namespaces
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}

	out := openEntries[K](s, c, gvr, namespaces, options)
	if !s.track(out, out.Close) {
		out.Close()
	}
	return out
}

// openEntries opens the memoized entries for one Watch call under s's mutex.
func openEntries[K Object](s *Set, c *Cluster, gvr schema.GroupVersionResource, namespaces []string, options *watchOptions) *Cache[K] {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := &Cache[K]{set: s, convert: identityConvert[K], selector: options.selector}
	for _, ns := range namespaces {
		key := memoKey{
			cluster:   c,
			gvr:       gvr,
			namespace: ns,
			selector:  options.selector.String(),
			resync:    options.resync,
			typ:       reflect.TypeFor[K](),
		}
		e, ok := s.entries[key]
		if !ok {
			e = newEntry[K](c, gvr, ns, options, s.wrapper)
			s.entries[key] = e
			go e.informer.Run(e.stopCh)
		} else {
			addMissingIndexers(e, options.indexers)
		}
		e.refcount++
		out.parts = append(out.parts, part{namespace: ns, entry: e, release: func() { s.release(key) }})
	}
	return out
}

// newEntry builds (but does not start) the memoized entry for one namespace
// of a Watch call that found no existing match.
func newEntry[K Object](c *Cluster, gvr schema.GroupVersionResource, namespace string, options *watchOptions, wrap InformerWrapper) *entry {
	selector := options.selector

	listFunc := func(ctx context.Context, lo metav1.ListOptions) (runtime.Object, error) {
		lo.LabelSelector = selector.String()
		return resourceInterface(c, gvr, namespace).List(ctx, lo)
	}
	watchFunc := func(ctx context.Context, lo metav1.ListOptions) (watch.Interface, error) {
		lo.LabelSelector = selector.String()
		return resourceInterface(c, gvr, namespace).Watch(ctx, lo)
	}
	rawLW := &cache.ListWatch{
		ListWithContextFunc:  listFunc,
		WatchFuncWithContext: watchFunc,
	}
	// ToListWatcherWithWatchListSemantics lets the reflector ask the
	// underlying client (via IsWatchListSemanticsUnSupported) whether it
	// can service the streaming watch-list protocol; clients that can't
	// (e.g. the dynamic fake client used in tests) fall back to plain
	// list+watch instead of hanging waiting for watch-list semantics that
	// will never arrive. This mirrors dynamicinformer.NewFilteredDynamicInformer.
	lw := cache.ToListWatcherWithWatchListSemantics(rawLW, c.Client())

	indexers := cache.Indexers{}
	indexNames := make(map[string]struct{}, len(options.indexers))
	for name, fn := range options.indexers {
		indexers[name] = fn
		indexNames[name] = struct{}{}
	}

	informer := cache.NewSharedIndexInformer(lw, &unstructured.Unstructured{}, options.resync, indexers)
	// SetTransform only fails if the informer has already started, which
	// cannot be true for a freshly constructed informer.
	if err := informer.SetTransform(transformFunc[K]); err != nil {
		panic(fmt.Sprintf("informers: unexpected error setting transform: %v", err))
	}
	if wrap != nil {
		informer = wrap(c.Client(), gvr, namespace, selector, informer)
	}

	return &entry{
		informer:   informer,
		stopCh:     make(chan struct{}),
		typeName:   reflect.TypeFor[K]().String(),
		indexNames: indexNames,
	}
}

// addMissingIndexers adds to e's already-running informer any named indexer
// in indexers that e does not already carry (per e.indexNames), via
// AddIndexers — which client-go supports on an informer that has already
// started. Names e already carries are left untouched; see Index.Name for
// why that's a silent no-op rather than an error. AddIndexers re-indexes
// the existing store under the Set mutex, so adding an index to a large,
// already-populated shared entry momentarily blocks other Set operations.
// Callers must hold the owning Set's mutex.
func addMissingIndexers(e *entry, indexers map[string]cache.IndexFunc) {
	missing := cache.Indexers{}
	for name, fn := range indexers {
		if _, ok := e.indexNames[name]; ok {
			continue
		}
		missing[name] = fn
	}
	if len(missing) == 0 {
		return
	}

	if err := e.informer.AddIndexers(missing); err != nil {
		panic(fmt.Sprintf("informers: unexpected error adding indexers: %v", err))
	}
	for name := range missing {
		e.indexNames[name] = struct{}{}
	}
}

// resourceInterface returns the dynamic.ResourceInterface for gvr, scoped
// to namespace when namespace is non-empty.
func resourceInterface(c *Cluster, gvr schema.GroupVersionResource, namespace string) dynamic.ResourceInterface {
	r := c.Client().Resource(gvr)
	if namespace == "" {
		return r
	}
	return r.Namespace(namespace)
}

// transformFunc converts objects flowing into the informer's store from
// *unstructured.Unstructured to K, so the store holds typed objects
// directly. Objects already of type K (which cache.DeletedFinalStateUnknown
// unwrapping can produce, or which tests may inject directly) pass through
// unchanged. cache.DeletedFinalStateUnknown is unwrapped, its inner object
// transformed, and re-wrapped.
func transformFunc[K Object](obj any) (any, error) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		inner, err := transformFunc[K](tombstone.Obj)
		if err != nil {
			return nil, err
		}
		tombstone.Obj = inner
		return tombstone, nil
	}

	if k, ok := obj.(K); ok {
		return k, nil
	}

	ro, ok := obj.(runtime.Object)
	if !ok {
		return nil, fmt.Errorf("informers: cannot transform object of type %T", obj)
	}
	return typed.UnstructuredObjToTypedObj[K](ro)
}
