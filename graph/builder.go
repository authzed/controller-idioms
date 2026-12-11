package graph

import (
	"slices"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/resource"
)

// Builder builds the informers.Cache and resource.Resource each Graph edge
// needs from one Conventions value, so the common path — declare
// Conventions, declare edges — never calls informers.Watch or resource.New
// directly. It is the facade over the explicit three-step path that
// resource.Resource.OwnerIndex documents (an index-only Resource for
// OwnerIndex, informers.Watch with that index, then the real Resource):
// Resource performs those same three steps once per kind, so a caller
// building straightforward edges never has to. Pass what it returns to
// component.NewManaged or adopt.New:
//
//	settings := b.Resource[*corev1.ConfigMap](configMapsGVR, newConfigMap)
//	graph.Owns(component.NewManaged(settings, ownerKey, hashKey, build))
//
// A Builder is an ordinary value: construct it with NewBuilder and call
// Resource (or Shared) once per kind a Graph's edges touch. It does not own
// the informers.Set or dynamic.Interface it wraps — neither is closed or
// otherwise modified by a Builder's lifetime.
//
// Builder is purely additive: it changes nothing about Owns, References, or
// resource.Resource, and a caller that needs a namespace, label selector,
// resync period, or any other informers.Option on a specific edge's cache
// can still build that edge's Resource explicitly, mixing explicit and
// Builder-built edges freely within one Graph.
type Builder struct {
	set     *informers.Set
	cluster *informers.Cluster
	client  dynamic.Interface
	conv    resource.Conventions
	opts    []informers.Option
}

// NewBuilder returns a Builder that builds Resources over set and cluster,
// reading and writing through client, using conv for every Resource it
// builds. opts are applied to every cache the Builder builds, ahead of the
// owner index option.
func NewBuilder(set *informers.Set, cluster *informers.Cluster, client dynamic.Interface, conv resource.Conventions, opts ...informers.Option) *Builder {
	return &Builder{set: set, cluster: cluster, client: client, conv: conv, opts: opts}
}

// Resource builds the informers.Cache[K] for gvr — indexed by
// resource.Resource.OwnerIndex, so the result is immediately usable by
// component.Managed and adopt.Config without any further
// informers.WithIndex wiring — and the resource.Resource[K, A] wrapping it,
// constructed with b's Conventions, client, and newPatch.
//
// The returned Cache is memoized on b's informers.Set exactly as a direct
// informers.Watch call would be (see informers.Set.Watch); closing it, if
// ever needed, remains the caller's responsibility.
func (b *Builder) Resource[K informers.Object, A resource.Adoptable[A]](
	gvr schema.GroupVersionResource,
	newPatch func(types.NamespacedName) A,
) *resource.Resource[K, A] {
	idx := resource.New[K, A](b.conv, nil, b.client, gvr, newPatch).OwnerIndex()
	opts := append(slices.Clone(b.opts), informers.WithIndex(idx))
	cache := b.set.Watch[K](b.cluster, gvr, opts...)
	return resource.New(b.conv, cache, b.client, gvr, newPatch)
}

// Shared builds one informers.Cache[K] for gvr carrying every conv's owner
// index (plus b's opts) and returns one resource.Resource per conv over it,
// in the order given. b's own Conventions are not used. Edges over the
// returned Resources share one cache, so WireRequeue registers one handler
// for all of them.
func (b *Builder) Shared[K informers.Object, A resource.Adoptable[A]](
	gvr schema.GroupVersionResource,
	newPatch func(types.NamespacedName) A,
	convs ...resource.Conventions,
) []*resource.Resource[K, A] {
	if len(convs) == 0 {
		return nil
	}
	opts := slices.Clone(b.opts)
	for _, conv := range convs {
		opts = append(opts, informers.WithIndex(resource.New[K, A](conv, nil, b.client, gvr, newPatch).OwnerIndex()))
	}
	cache := b.set.Watch[K](b.cluster, gvr, opts...)
	out := make([]*resource.Resource[K, A], 0, len(convs))
	for _, conv := range convs {
		out = append(out, resource.New(conv, cache, b.client, gvr, newPatch))
	}
	return out
}
