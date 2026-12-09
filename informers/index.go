package informers

import (
	"fmt"

	"k8s.io/client-go/tools/cache"
)

// Index is a named lookup function for objects of type K, usable with
// WithIndex to add it to a watch's informer and with Cache.ByIndex to query
// it.
//
// Name identifies the index on the underlying informer: when a Watch call
// shares an existing memoized entry (see Watch) that already carries an
// index with this Name, WithIndex leaves it as-is rather than re-adding it.
// Index names therefore must identify stable definitions — if two WithIndex
// calls that could share an entry use the same Name with different Fns, the
// Fn installed by whichever call created (or first extended) the entry wins,
// silently.
type Index[K Object] struct {
	// Name identifies this index. See the Index doc comment for the
	// stability requirement this implies across shared entries.
	Name string
	// Fn computes the index values for a single object of type K. An object
	// may contribute zero, one, or several values to the index.
	Fn func(K) []string
}

// WithIndex adds a named index to the watch's underlying informer, queryable
// afterward via Cache.ByIndex. If the Watch call this Option is passed to
// creates a new memoized entry, the index is built into the informer at
// construction time. If it instead shares an existing entry (see Watch),
// the index is added to that entry's already-running informer via
// AddIndexers — unless the entry already carries an index with this Name,
// in which case WithIndex is a silent no-op (see Index.Name).
func WithIndex[K Object](idx Index[K]) Option {
	return func(o *watchOptions) {
		o.indexers[idx.Name] = func(obj any) ([]string, error) {
			k, ok := obj.(K)
			if !ok {
				var zero K
				return nil, fmt.Errorf("informers: index %q: object of type %T is not %T", idx.Name, obj, zero)
			}
			return idx.Fn(k), nil
		}
	}
}

// ByIndex returns the objects in the watch's store for which idx.Fn returned
// value among its results. idx.Name must have been added to the underlying
// informer via WithIndex (directly or through a shared entry — see
// WithIndex) or AddIndex; otherwise ByIndex returns an error.
//
// The returned objects are shared with the informer cache and must not be
// modified; deep-copy before mutating.
func (c *Cache[K]) ByIndex(idx Index[K], value string) ([]K, error) {
	var out []K
	for _, p := range c.parts {
		items, err := p.entry.informer.GetIndexer().ByIndex(idx.Name, value)
		if err != nil {
			return nil, fmt.Errorf("informers: index %q: %w", idx.Name, err)
		}
		for _, item := range items {
			k, err := c.convert(item)
			if err != nil {
				continue
			}
			out = append(out, k)
		}
	}
	return out, nil
}

// AddIndex registers idx on this Cache's already-running informer via
// AddIndexers — the same path WithIndex uses to extend a shared entry —
// queryable afterward through ByIndex. Consistent with the stable-
// definition contract documented on Index.Name, adding an index under a
// name the informer already carries is a silent no-op that returns nil,
// even if idx.Fn differs from the name already installed.
//
// AddIndex re-indexes the existing store, so adding an index to a large,
// already-populated Cache takes proportionally longer. For a Cache obtained
// from Watch, this happens under the owning Set's mutex, momentarily
// blocking other operations against that Set.
func (c *Cache[K]) AddIndex(idx Index[K]) error {
	fn := func(obj any) ([]string, error) {
		k, ok := obj.(K)
		if !ok {
			var zero K
			return nil, fmt.Errorf("informers: index %q: object of type %T is not %T", idx.Name, obj, zero)
		}
		return idx.Fn(k), nil
	}

	if c.set != nil {
		c.set.mu.Lock()
		defer c.set.mu.Unlock()
	}

	for _, p := range c.parts {
		e := p.entry
		if _, ok := e.indexNames[idx.Name]; ok {
			continue
		}
		if err := e.informer.AddIndexers(cache.Indexers{idx.Name: fn}); err != nil {
			return fmt.Errorf("informers: adding index %q: %w", idx.Name, err)
		}
		if e.indexNames == nil {
			e.indexNames = make(map[string]struct{})
		}
		e.indexNames[idx.Name] = struct{}{}
	}
	return nil
}
