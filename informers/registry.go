package informers

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/typed"
)

// FromRegistry adapts an informer already registered with r under key as a
// Cache[K], for callers that want the Cache API (List, Get, ByIndex,
// AddEventHandler, ...) over an informer created and owned elsewhere — for
// example one wired up via a shared typed.Registry rather than through
// Watch.
//
// The returned Cache is NOT memoized: it is not added to any Set, does not
// affect any refcount, and Close on it never stops the underlying informer.
// Only r's owner controls that informer's lifetime (typically via the
// context passed to its factory's Start). Close on a Cache returned by
// FromRegistry removes only the event-handler registrations made through
// that Cache, exactly as it does for a Cache from Watch.
//
// typed.Registry informers store *unstructured.Unstructured, not K (unlike
// a Cache from Watch, whose entry's informer converts to K on write — see
// the informers package doc). The returned Cache instead converts on every
// read (Get, List, ByIndex), via typed.UnstructuredObjToTypedObj. This is a
// small per-read cost in exchange for reading the registry's store live
// rather than maintaining a second, duplicated cache.
//
// ByIndex works through the returned Cache exactly when the registry's
// informer already carries the named index — indexes on a registry
// informer come from however that informer was wired up (e.g. AddIndexers
// against the factory before it started, or a later AddIndex call), not
// from WithIndex, which only applies to informers built by Watch. List and
// ByIndex silently skip store objects that fail unstructured→K conversion,
// so a type mismatch shows up as missing items rather than an error.
//
// FromRegistry returns an error if key is not registered with r; see
// typed.Registry.InformerForKey.
func FromRegistry[K Object](r *typed.Registry, key typed.RegistryKey) (*Cache[K], error) {
	informer, err := r.InformerForKey(key)
	if err != nil {
		return nil, fmt.Errorf("informers: FromRegistry: %w", err)
	}

	return newAdapterCache[K](informer), nil
}

// newAdapterCache builds a Cache[K] over an informer this package does not
// own: it wraps informer in a bare entry (so Cache's read/write methods,
// which all go through entry.informer, work unmodified) but wires convert
// to convert-on-read and release to a no-op, so Close never reaches into a
// Set or stops informer.
func newAdapterCache[K Object](informer cache.SharedIndexInformer) *Cache[K] {
	return &Cache[K]{
		parts:   []part{{entry: &entry{informer: informer}, release: func() {}}},
		convert: adapterConvert[K],
	}
}

// adapterConvert converts a store entry read through a FromRegistry Cache
// from *unstructured.Unstructured to K. Objects already of type K pass
// through unchanged, mirroring transformFunc's tolerance of pre-converted
// objects on the Watch path.
func adapterConvert[K Object](obj any) (K, error) {
	if k, ok := obj.(K); ok {
		return k, nil
	}

	ro, ok := obj.(runtime.Object)
	if !ok {
		var zero K
		return zero, fmt.Errorf("informers: cannot convert object of type %T", obj)
	}
	return typed.UnstructuredObjToTypedObj[K](ro)
}
