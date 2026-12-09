// Package resource lets a controller declare once how it marks the objects
// it manages, where it would otherwise spell out its field manager, managed
// label and owner annotations at every apply and in every selector and index
// until they drift apart.
//
// Example shows the idea: a Widget's ConfigMap is applied with labels and an
// owner annotation asked of one Conventions, and the watch selector and the
// Resource's owner index, built from the same Conventions, select it and
// read its owner back.
//
// # What a Resource is
//
// A Resource[K, A] ties together five values:
//
//   - a Conventions, naming the field manager, managed label, and
//     owner-annotation prefix a controller uses;
//   - a *informers.Cache[K], the typed, memoized cache for the
//     GroupVersionResource this Resource operates on;
//   - a dynamic.Interface, the client Apply, Delete, and Exists issue calls
//     through;
//   - the GroupVersionResource itself; and
//   - a newPatch constructor, func(types.NamespacedName) A, that returns an
//     empty apply configuration for a given name — the one closure that
//     knows how to build an A.
//
// New combines them into a *Resource[K, A]; a Resource is an ordinary value
// afterward, safe to pass around and share. It does not own the Cache it
// wraps — closing that Cache remains the caller's responsibility.
//
// # What's derived
//
// Everything else a controller needs against this resource is derived from
// those five values rather than passed in separately:
//
//   - Apply, Delete, Exists, and GetFromCache are the create/update, delete,
//     live-check, and cache-read operations, all scoped to this Resource's
//     client, Cache, and GroupVersionResource.
//   - Conventions.ManagedLabels, Conventions.OwnerAnnotationKey, and
//     Conventions.OwnerFieldManager are the label map, per-owner annotation
//     key, and per-owner field manager a caller applies with — computed
//     from Conventions alone, so Apply calls across a controller never
//     invent their own variant of any of them.
//   - OwnerIndex derives the reverse index from owner
//     (types.NamespacedName.String) to the objects annotated as owned by
//     that owner, keyed by Conventions.OwnerAnnotationPrefix. Passed to
//     informers.WithIndex when building the Cache a Resource wraps, and
//     queried afterward through ByOwnerIndex, it reproduces
//     adopt.OwnerKeysFromMeta's key shape exactly — without either side
//     ever naming that shape explicitly. See ExampleResource_ByOwnerIndex.
//   - Fetch is a state step that reads one object from the cache into the
//     context, and ends the pass (or requeues, or continues) when it is
//     missing. See ExampleFetch.
//
// # Existing on-cluster conventions
//
// Optional Conventions fields let a controller describe objects it did not
// label itself. OwnerLabelKey names a label whose value is an owner's name,
// OwnerScopeLabel restricts ownership (and the managed labels) to objects
// carrying a role label so several Resources can share one cache with
// distinct OwnerIndex names, and OwnerFieldManagerPrefix replaces the
// default per-owner field manager prefix. Zero values keep the defaults.
// When a cache already carries an owner index, or no single index answers,
// WithOwnerIndex and WithOwnerLookup replace the derived one.
//
// OwnerNamespaceLabel is for objects that live apart from their owner: in
// another namespace, or on another cluster, where an owner reference cannot
// reach. Generated objects carry Conventions.OwnerLabels(owner), and
// OwnerKeys reads the owner's namespace back from that label, so the owner
// index finds the owner across the gap. See ExampleConventions_OwnerKeys.
//
// # The consistency argument
//
// Before resource, a controller's managed label, owner-annotation prefix, field
// managers, and the index function scanning for that same prefix were each
// written out at every call site that needed them. Two footguns followed
// directly from that repetition:
//
//   - a label-filtered watch selector and the labels an Apply call actually
//     writes could drift out of sync, since nothing forced them to agree;
//   - an owner-annotation prefix and the index function's own
//     hard-coded prefix could likewise drift, since the index was free to
//     scan for a different string than Apply wrote.
//
// With resource, the labels and annotation a caller puts on a patch (through
// ManagedLabels and OwnerAnnotationKey), the label selector it builds for its
// watch, and OwnerIndex's scan all come from one Conventions. No call site
// repeats the label or the prefix as a literal, and the index reads exactly
// what the apply wrote. The caller puts those marks on each patch it builds,
// including in component.Managed's Build. The adopt steps, which take a
// Resource, put them on the objects they adopt.
//
// # Usage
//
// A Resource is typically constructed once per resource a controller
// manages, using a Conventions shared across every Resource that controller
// builds. Steps that read an object's key from the context take a
// typedctx.MustValueContext, which ctxkey.Key and typedctx's keys all
// satisfy, and steps that store an object take a ctxkey.ContextSet.
//
// A watch selector built from ManagedLabels() is correct only while
// OwnerScopeLabel is empty. When OwnerScopeLabel is set, the watch selector
// must use only the base managed label (ManagedLabel mapped to
// ManagedLabelValue), never ManagedLabels(): ManagedLabels() includes the
// scope label, so the cache would never see an object that carries the
// managed label but not yet the scope label, and the adopt steps could never
// see such an object to add the scope label.
//
//	conv := resource.Conventions{
//	    FieldManager:          "widget-controller",
//	    ManagedLabel:          "example.authzed.com/managed",
//	    OwnerAnnotationPrefix: "example.authzed.com/owned-by-",
//	}
//
//	ownerIndex := resource.New[*corev1.ConfigMap](conv, nil, client, configMapGVR, newConfigMapPatch).OwnerIndex()
//	cache := set.Watch[*corev1.ConfigMap](cluster, configMapGVR,
//	    informers.WithIndex(ownerIndex),
//	    informers.WithSelector(labels.SelectorFromSet(conv.ManagedLabels())),
//	)
//	defer cache.Close()
//
//	configMaps := resource.New(conv, cache, client, configMapGVR, newConfigMapPatch)
//
//	state.Run(ctx, state.Sequence(
//	    resource.Fetch(configMaps, ctxSettingsName, ctxSettings),
//	    useSettings,
//	    queue.Done,
//	))
package resource
