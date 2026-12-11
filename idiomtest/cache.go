package idiomtest

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/resource"
)

// Cache builds a synced typed informers.Cache[K] for gvr, scoped by opts,
// watching through f.Set() -- so a call sharing a (gvr, namespace,
// selector, resync, K) tuple with an earlier call reuses that call's
// underlying informer rather than starting a new one (see
// informers.Set.Watch). It fails the test via t.Fatal if the informer
// doesn't complete its initial sync within a few seconds, and registers the
// returned Cache's Close to run when f.Close is called (directly, or via the
// t.Cleanup backstop New installs -- see Fixture.Close).
func (f *Fixture) Cache[K informers.Object](gvr schema.GroupVersionResource, opts ...informers.Option) *informers.Cache[K] {
	f.t.Helper()

	c := f.set.Watch[K](f.cluster, gvr, opts...)

	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	defer cancel()
	if !c.WaitForSync(ctx) {
		f.t.Fatalf("idiomtest: informer for %s did not sync within %s", gvr, syncTimeout)
	}

	f.closers = append(f.closers, c.Close)
	f.caches = append(f.caches, CacheHandle{
		GVR:    gvr,
		Covers: c.Covers,
		List: func() []runtime.Object {
			items := c.List(labels.Everything())
			out := make([]runtime.Object, 0, len(items))
			for _, item := range items {
				out = append(out, item)
			}
			return out
		},
	})
	return c
}

// CacheHandle pairs a Cache built by this Fixture with the
// GroupVersionResource it watches -- see Caches.
type CacheHandle struct {
	// GVR is the GroupVersionResource the Cache watches.
	GVR schema.GroupVersionResource
	// Covers reports whether a live object is in the Cache's scope (see
	// informers.Cache.Covers).
	Covers func(metav1.Object) bool
	// List lists every object currently in the Cache's store -- the same
	// objects the informer holds (see Cache.List's sharing contract), not
	// copies.
	List func() []runtime.Object
}

// Caches returns one handle per Cache (or NewResource-built Cache) this
// Fixture has constructed so far, in construction order. Use a handle's
// List to compare a cache's contents before and after a reconcile (e.g. to
// detect a step that mutated a cached object in place instead of
// deep-copying before writing), or to compare a cache against a live read
// of its GVR through Client.
func (f *Fixture) Caches() []CacheHandle {
	return f.caches
}

// NewResource builds a resource.Resource[K, A]: a Cache for gvr with
// resource.Resource.OwnerIndex() already installed, paired with conv,
// Client, gvr, and newPatch -- the block every idiom package's tests
// otherwise assemble by hand (build a seed Resource to obtain its owner
// index, watch a Cache with that index installed, wait for sync, build the
// real Resource over that Cache).
func (f *Fixture) NewResource[K informers.Object, A resource.Adoptable[A]](
	conv resource.Conventions,
	gvr schema.GroupVersionResource,
	newPatch func(types.NamespacedName) A,
) *resource.Resource[K, A] {
	f.t.Helper()

	seed := resource.New[K](conv, nil, f.client, gvr, newPatch)
	idx := seed.OwnerIndex()

	cache := f.Cache[K](gvr, informers.WithIndex(idx))
	return resource.New(conv, cache, f.client, gvr, newPatch)
}
