package graph

import (
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kcache "k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/informers"
)

type wireConfig struct {
	routeBy func(metav1.Object) []string
}

// WireOption configures (*Graph).WireRequeue.
type WireOption func(*wireConfig)

// RouteBy replaces every edge's OwnerIndex().Fn for routing: fn returns the
// owner keys ("namespace/name", the same form an index Fn returns) to
// enqueue for an event's object. The owner indexes themselves are
// unaffected; only which owners an event requeues changes.
func RouteBy(fn func(metav1.Object) []string) WireOption {
	return func(c *wireConfig) { c.routeBy = fn }
}

// WireRequeue registers add/update/delete requeue handlers for the edges in
// g (see Owns, References, and Watches): one handler per distinct
// *informers.Cache, in the Define order of each cache's first edge. Each
// handler extracts the event object's owner keys — by default the union of
// the OwnerIndex().Fn of every edge over that cache, the same functions that
// populate the owner reverse-indexes, so wiring can never drift from
// indexing; or the RouteBy function, if given — and calls enqueue once per
// distinct owner found in that one event. Edges whose Resources share one
// cache value (see Builder.Shared) therefore enqueue each owner once per
// event, not once per edge.
//
// Concurrency: A Graph with multiple caches registers handlers on multiple
// informers, so enqueue may be called CONCURRENTLY from different informer
// goroutines. The enqueue function must be safe for concurrent use (e.g.,
// workqueue.Add is; a naive closure over a map or slice is not).
//
// Registrations belong to the underlying informers.Cache they're added
// through: closing an edge's cache deregisters its handlers (see
// informers.Cache.Close), so WireRequeue itself never needs to be undone
// directly.
//
// Partial registration: WireRequeue attempts every cache even if an earlier
// one fails — most commonly because an edge's resource cache is nil, which
// happens when a Resource was built index-only (see resource.New) rather than
// over a live informers.Cache — and returns the errors.Join of every failure,
// or nil if every cache wired successfully. On error, caches registered
// before the failure are already live; the caller should not re-invoke
// WireRequeue on a rebuilt Graph without closing the affected caches first.
//
// Idempotency: WireRequeue is not idempotent. Calling it twice on the same
// Graph registers every handler twice.
func (g *Graph) WireRequeue(enqueue func(types.NamespacedName), opts ...WireOption) error {
	var cfg wireConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	var errs []error
	var order []any
	groups := make(map[any][]Edge)
	for _, e := range g.edges {
		if e.cache == nil {
			errs = append(errs, fmt.Errorf("graph: cannot wire %s: resource cache is nil", e.kind))
			continue
		}
		if _, ok := groups[e.cache]; !ok {
			order = append(order, e.cache)
		}
		groups[e.cache] = append(groups[e.cache], e)
	}

	for _, c := range order {
		edges := groups[c]
		if err := edges[0].register(routeFor(cfg, edges), enqueue); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// routeFor returns RouteBy if set, else the union of edges' owner keys (routeToOwner dedupes).
func routeFor(cfg wireConfig, edges []Edge) func(obj any) []string {
	if cfg.routeBy != nil {
		return func(obj any) []string {
			o, ok := obj.(metav1.Object)
			if !ok {
				return nil
			}
			return cfg.routeBy(o)
		}
	}
	if len(edges) == 1 {
		return edges[0].ownerKeys
	}
	return func(obj any) []string {
		keys := make([]string, 0, len(edges))
		for _, e := range edges {
			keys = append(keys, e.ownerKeys(obj)...)
		}
		return keys
	}
}

// wireOwnerRequeue registers add/update/delete handlers on cache that route
// each event through the routing pipeline built by routingPipeline (see
// route.go), whose terminal calls enqueue once per distinct owner
// NamespacedName ownerKeys finds on the event's object.
//
// The pipeline is built once, here, and every event runs it from
// context.Background() (see routeEvent) — WireRequeue takes no
// context.Context, so there is no request-scoped ctx to derive from.
//
// The update handler routes the new object only: an owner annotation
// present on the old object but removed by the update is not a case
// Owns/References callers create (ownership annotations are not mutated
// after adoption), and mirroring the add/delete handling keeps the three
// handlers' owner-extraction logic identical.
func wireOwnerRequeue[K informers.Object](cache *informers.Cache[K], ownerKeys func(K) []string, enqueue func(types.NamespacedName)) error {
	pipeline := routingPipeline(ownerKeys, enqueue)
	handleEvent := func(obj any) {
		routeEvent(context.Background(), pipeline, obj)
	}

	_, err := cache.AddEventHandler(kcache.ResourceEventHandlerFuncs{
		AddFunc:    handleEvent,
		UpdateFunc: func(_, newObj any) { handleEvent(newObj) },
		DeleteFunc: handleEvent,
	})
	return err
}
