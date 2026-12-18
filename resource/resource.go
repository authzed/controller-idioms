package resource

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/controller-idioms/client"
	"github.com/authzed/controller-idioms/informers"
)

// Annotator is any type that can have annotations added to it. All standard
// applyconfiguration packages from client-go implement this type. Custom
// types should implement it themselves.
//
// This mirrors adopt.Annotator exactly; it is redeclared here rather than
// imported so that resource does not depend on adopt.
type Annotator[A any] interface {
	WithAnnotations(entries map[string]string) A
}

// Labeler is any type that can have labels added to it. All standard
// applyconfiguration packages from client-go implement this type. Custom
// types should implement it themselves.
//
// This mirrors adopt.Labeler exactly; it is redeclared here rather than
// imported so that resource does not depend on adopt.
type Labeler[A any] interface {
	WithLabels(entries map[string]string) A
}

// Adoptable is any type that can be labelled and annotated — typically an
// apply configuration, such as applycorev1.ConfigMapApplyConfiguration.
//
// This mirrors adopt.Adoptable exactly; it is redeclared here rather than
// imported so that resource does not depend on adopt.
type Adoptable[A any] interface {
	Annotator[A]
	Labeler[A]
}

// Resource ties together a Conventions, a typed informers.Cache, a dynamic
// client, the GroupVersionResource the two operate on, and a constructor
// for that resource's apply configuration. Apply, Delete, Exists and
// GetFromCache are scoped to its client, cache and GVR. The owner index is
// derived from its Conventions, the same value a caller asks for the labels
// and owner annotation it puts on each patch, so the index reads what the
// apply wrote.
//
// A *Resource[K, A] is an ordinary value: construct it with New, pass it
// around, and share it freely. It does not own the informers.Cache it wraps;
// closing that Cache remains the caller's responsibility. Because several
// components can share one Resource, its With methods return a changed copy
// and leave the receiver as it was.
type Resource[K informers.Object, A Adoptable[A]] struct {
	conv     Conventions
	cache    *informers.Cache[K]
	client   dynamic.Interface
	gvr      schema.GroupVersionResource
	newPatch func(types.NamespacedName) A
	// ownerIndex, when set, replaces the index derived from conv.
	ownerIndex *informers.Index[K]
	// ownerLookup, when set, answers ByOwnerIndex in place of an index.
	ownerLookup func(owner string) ([]K, error)
}

// New returns a Resource combining conv, cache, client, gvr, and newPatch.
// cache is not required to already carry the index returned by
// (*Resource).OwnerIndex — since that method only reads conv, a Resource may
// be constructed with a nil or indexless cache purely to obtain the Index
// to pass to informers.WithIndex when building the cache a caller intends to
// use for real. Reads through a nil cache (GetFromCache, ByOwnerIndex)
// panic with a descriptive message rather than dereferencing nil.
func New[K informers.Object, A Adoptable[A]](
	conv Conventions,
	cache *informers.Cache[K],
	client dynamic.Interface,
	gvr schema.GroupVersionResource,
	newPatch func(types.NamespacedName) A,
) *Resource[K, A] {
	return &Resource[K, A]{
		conv:     conv,
		cache:    cache,
		client:   client,
		gvr:      gvr,
		newPatch: newPatch,
	}
}

// Conventions returns the Conventions this Resource was constructed with.
func (b *Resource[K, A]) Conventions() Conventions {
	return b.conv
}

// GVR returns the resource this Resource reads and writes.
func (b *Resource[K, A]) GVR() schema.GroupVersionResource {
	return b.gvr
}

// Cache returns the informers.Cache this Resource was constructed with. It
// returns nil, un-panicking, for an index-only Resource (see New) — callers
// that need to read through the cache should go through requireCache (or
// GetFromCache/ByOwnerIndex, which already do) rather than dereferencing
// this result directly.
func (b *Resource[K, A]) Cache() *informers.Cache[K] {
	return b.cache
}

// requireCache returns this Resource's informers.Cache, panicking with a
// descriptive message if it is nil. An index-only Resource (see New) has no
// cache to read through; constructing one with a real cache is the only
// fix.
func (b *Resource[K, A]) requireCache() *informers.Cache[K] {
	if b.cache == nil {
		panic("resource: Resource has no informers.Cache; index-only Resources cannot serve reads — construct one with a cache")
	}
	return b.cache
}

// NewPatch returns an empty apply configuration for nn, using the
// constructor this Resource was created with.
func (b *Resource[K, A]) NewPatch(nn types.NamespacedName) A {
	return b.newPatch(nn)
}

// resourceInterface returns the dynamic.ResourceInterface for this
// Resource's GroupVersionResource, scoped to namespace when namespace is
// non-empty.
func (b *Resource[K, A]) resourceInterface(namespace string) dynamic.ResourceInterface {
	r := b.client.Resource(b.gvr)
	if namespace == "" {
		return r
	}
	return r.Namespace(namespace)
}

// Apply server-side-applies patch against nn using fieldManager and force,
// and returns the result as K. patch is sent as its JSON, as
// client.Typed.Apply sends it, so it is typically an apply configuration
// (e.g. applycorev1.ConfigMapApplyConfiguration) rather than a full object.
// The call is namespace-scoped when nn.Namespace is non-empty.
func (b *Resource[K, A]) Apply(ctx context.Context, nn types.NamespacedName, patch A, fieldManager string, force bool) (K, error) {
	return client.For[K](b.client, b.gvr).Apply(ctx, nn.Namespace, nn.Name, patch, metav1.ApplyOptions{
		FieldManager: fieldManager,
		Force:        force,
	})
}

// DeleteOption customizes the DeleteOptions sent by Resource.Delete.
type DeleteOption func(*metav1.DeleteOptions)

// WithPropagation sets the deletion propagation policy.
func WithPropagation(p metav1.DeletionPropagation) DeleteOption {
	return func(o *metav1.DeleteOptions) { o.PropagationPolicy = &p }
}

// Delete deletes the object identified by nn.
func (b *Resource[K, A]) Delete(ctx context.Context, nn types.NamespacedName, opts ...DeleteOption) error {
	var do metav1.DeleteOptions
	for _, opt := range opts {
		opt(&do)
	}
	return b.resourceInterface(nn.Namespace).Delete(ctx, nn.Name, do)
}

// Exists performs a live GET against the client for nn, returning nil if
// the object exists and an error (typically satisfying
// apierrors.IsNotFound) otherwise.
func (b *Resource[K, A]) Exists(ctx context.Context, nn types.NamespacedName) error {
	_, err := b.resourceInterface(nn.Namespace).Get(ctx, nn.Name, metav1.GetOptions{})
	return err
}

// GetFromCache returns the object identified by nn from this Resource's
// informers.Cache, and whether it was present. It panics with a descriptive
// message if this Resource is index-only (see New) and so has no cache to
// read through.
//
// The returned object is shared with the informer cache and must not be
// modified; deep-copy before mutating.
func (b *Resource[K, A]) GetFromCache(nn types.NamespacedName) (K, bool) {
	return b.requireCache().Get(nn.Namespace, nn.Name)
}

// ownerIndexName identifies the index returned by OwnerIndex on the
// underlying informer. It is derived from the owner annotation prefix so
// that two Resources with the same Conventions (and therefore the same
// owner annotation shape) name the index identically — which matters when
// they share a memoized informers entry (see informers.Watch). The owner
// label key and scope label, when set, are part of the name so that
// Resources with different owner shapes can share one cache.
func ownerIndexName(conv Conventions) string {
	name := "resource:owner:" + conv.OwnerAnnotationPrefix
	if conv.OwnerLabelKey != "" {
		name += "|label:" + conv.OwnerLabelKey
	}
	if conv.OwnerScopeLabel != "" {
		name += "|scope:" + conv.OwnerScopeLabel
	}
	if conv.OwnerNamespaceLabel != "" {
		name += "|namespace:" + conv.OwnerNamespaceLabel
	}
	return name
}

// OwnerIndex returns the reverse index from owner ("namespace/name",
// matching types.NamespacedName.String) to the objects annotated as owned
// by that owner, keyed by this Resource's Conventions.OwnerAnnotationPrefix.
// The namespace half of each key is the annotated object's own namespace,
// as adopt.OwnerKeysFromMeta keys it, unless Conventions.OwnerNamespaceLabel
// is set and the object carries that label; then it is the label's value.
// See Conventions.OwnerKeys.
//
// Pass the result to informers.WithIndex when building the informers.Cache
// this Resource (or an equivalent one sharing its Conventions) will use;
// query it afterward via Cache.ByIndex. OwnerIndex only reads this
// Resource's Conventions, so it may be called before the Resource's cache
// has that index installed — see New.
func (b *Resource[K, A]) OwnerIndex() informers.Index[K] {
	if b.ownerIndex != nil {
		return *b.ownerIndex
	}
	conv := b.conv
	return informers.Index[K]{
		Name: ownerIndexName(conv),
		Fn: func(k K) []string {
			return conv.OwnerKeys(k)
		},
	}
}

// WithOwnerIndex returns a copy of b whose OwnerIndex (and so ByOwnerIndex)
// is idx instead of the index derived from b's Conventions. Use it when the
// cache already carries an owner index that Conventions cannot express, such
// as one that also filters on a label's value, or one other code queries by
// its own name. idx must key objects by owner as
// types.NamespacedName.String does, and must agree with the ownership
// annotations the Conventions write, or ByOwnerIndex will not find the
// objects a caller applied for an owner.
func (b *Resource[K, A]) WithOwnerIndex(idx informers.Index[K]) *Resource[K, A] {
	out := *b
	out.ownerIndex = &idx
	return &out
}

// WithOwnerLookup returns a copy of b whose ByOwnerIndex answers with lookup
// instead of querying one index. Use it when no single index on the cache
// ties objects to their owner: for example, when an owner's objects are
// found by querying an index under more than one key. lookup is called with
// the owner as types.NamespacedName.String formats it, and must agree with
// the ownership annotations the Conventions write, as for WithOwnerIndex.
func (b *Resource[K, A]) WithOwnerLookup(lookup func(owner string) ([]K, error)) *Resource[K, A] {
	out := *b
	out.ownerLookup = lookup
	return &out
}

// ByOwnerIndex returns the objects OwnerIndex ties to owner (matching
// types.NamespacedName.String), querying this Resource's informers.Cache, or
// the lookup set by WithOwnerLookup. It panics with a descriptive message if
// this Resource is index-only (see New) and so has no cache to query —
// Cache() must have been built with informers.WithIndex(OwnerIndex()), or
// every call returns an index-not-found error.
func (b *Resource[K, A]) ByOwnerIndex(owner string) ([]K, error) {
	if b.ownerLookup != nil {
		return b.ownerLookup(owner)
	}
	return b.requireCache().ByIndex(b.OwnerIndex(), owner)
}
