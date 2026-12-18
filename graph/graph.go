package graph

import (
	"fmt"

	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/controller-idioms/adopt"
	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// Edge is one declared relationship between a controller's owner object
// and another kind. Construct an Edge with Owns, References, or Watches; its
// type-erased fields are populated by whichever constructor built it, so a
// []Edge can hold a mix of owned and referenced kinds without exposing
// their type parameters to Graph.
type Edge struct {
	// adopt is the state.NewStep that adopts this edge's kind, set by
	// References and left nil by Owns.
	adopt state.NewStep
	// ensure is the state.NewStep that reconciles this edge's kind, set
	// by Owns and left nil by References.
	ensure state.NewStep
	// kind names the edge's constructor and type, for wiring errors.
	kind string
	// cache is the *informers.Cache[K] identity WireRequeue groups by; nil if index-only.
	cache any
	// ownerKeys runs OwnerIndex().Fn on an event object, nil for other types.
	ownerKeys func(obj any) []string
	// register adds requeue handlers on cache that route each event through route.
	register func(route func(obj any) []string, enqueue func(types.NamespacedName)) error
}

// wiring returns an Edge carrying only r's requeue wiring.
func wiring[K informers.Object, A resource.Adoptable[A]](kind string, r *resource.Resource[K, A]) Edge {
	var zero K
	e := Edge{kind: fmt.Sprintf("%s[%T]", kind, zero)}
	cache := r.Cache()
	if cache == nil {
		return e
	}
	idx := r.OwnerIndex()
	e.cache = cache
	e.ownerKeys = func(obj any) []string {
		k, ok := obj.(K)
		if !ok {
			return nil
		}
		return idx.Fn(k)
	}
	e.register = func(route func(any) []string, enqueue func(types.NamespacedName)) error {
		return wireOwnerRequeue(cache, func(k K) []string { return route(k) }, enqueue)
	}
	return e
}

// Owns declares a child kind the controller generates and keeps in sync
// with its owner: m.Ensure() becomes this edge's contribution to
// (*Graph).EnsureOwned, and requeue handlers are wired over
// m.Resource().Cache().
func Owns[K informers.Object, A resource.Adoptable[A]](m *component.Managed[K, A]) Edge {
	e := wiring("Owns", m.Resource())
	e.ensure = m.Ensure()
	return e
}

// Watches declares a kind whose events should requeue its owner but which
// the controller neither adopts nor generates: it contributes nothing to
// Adopt, EnsureOwned, or Steps, and requeue handlers are wired over
// r.Cache() exactly as for Owns and References.
func Watches[K informers.Object, A resource.Adoptable[A]](r *resource.Resource[K, A]) Edge {
	return wiring("Watches", r)
}

// References declares an existing object the controller adopts on behalf
// of its owner: adopt.Adopt(cfg, opts...) becomes this edge's contribution
// to (*Graph).Adopt, and requeue handlers are wired over
// cfg.Resource().Cache().
//
// K is constrained by adopt.Object (rather than the plain informers.Object
// Owns accepts) because cfg's type, adopt.Config[K, A], already requires
// it: adopt.Object embeds comparable on top of informers.Object's
// runtime.Object and metav1.Object, and every concrete K used with
// adopt.Config already satisfies it (pointer types are comparable), so
// this is not a narrowing of what callers can pass.
func References[K adopt.Object, A resource.Adoptable[A]](cfg *adopt.Config[K, A], opts ...adopt.VisibleOption) Edge {
	e := wiring("References", cfg.Resource())
	e.adopt = adopt.Adopt(cfg, opts...)
	return e
}

// Graph is the fixed set of relationships a controller declares between
// its owner object and the other kinds it touches. Build one with Define
// and derive pipeline steps from it with Adopt, EnsureOwned, and Steps.
type Graph struct {
	// edges holds every Edge passed to Define, in the order given —
	// every derivation iterates them in this order.
	edges []Edge
}

// Define builds a Graph from edges, preserving the order they're given in:
// every derivation off the returned Graph (Adopt, EnsureOwned, Steps, and
// WireRequeue) evaluates edges in this same order.
func Define(edges ...Edge) *Graph {
	return &Graph{edges: edges}
}

// Adopt returns the state.NewStep that adopts every References edge in g,
// in Define order. A Graph with no References edges returns state.Noop, so
// composing Adopt into a larger pipeline is always safe even when g
// declares only Owns edges.
func (g *Graph) Adopt() state.NewStep {
	var steps []state.NewStep
	for _, e := range g.edges {
		if e.adopt != nil {
			steps = append(steps, e.adopt)
		}
	}
	if len(steps) == 0 {
		return state.Noop
	}
	return state.Sequence(steps...)
}

// EnsureOwned returns the state.NewStep that reconciles every Owns edge in
// g, in Define order. A Graph with no Owns edges returns state.Noop, so
// composing EnsureOwned into a larger pipeline is always safe even when g
// declares only References edges.
func (g *Graph) EnsureOwned() state.NewStep {
	var steps []state.NewStep
	for _, e := range g.edges {
		if e.ensure != nil {
			steps = append(steps, e.ensure)
		}
	}
	if len(steps) == 0 {
		return state.Noop
	}
	return state.Sequence(steps...)
}

// Steps returns the full per-reconcile pipeline for g: every References
// edge adopted (see Adopt), then every Owns edge reconciled (see
// EnsureOwned), both in Define order.
//
//	state.Sequence(g.Steps(), queue.Done)
func (g *Graph) Steps() state.NewStep {
	return state.Sequence(g.Adopt(), g.EnsureOwned())
}
