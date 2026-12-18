// Package graph lets a controller list once what it owns, references and
// watches, where it would otherwise write the ensure steps, the adopt steps
// and the event handlers that requeue an owner separately, and let them
// drift apart.
//
// Example shows the idea: one Graph declares a Widget's settings ConfigMap
// (Owns) and the Secret it references (References). Steps creates the one
// and adopts the other, and WireRequeue routes an edit to the ConfigMap
// back to the Widget's key, through the same owner index the steps use.
//
// # What a Graph is
//
// An Edge is one declared relationship, built with Owns (over a
// component.Managed), References (over an adopt.Config), or Watches (over a
// *resource.Resource, for kinds that only requeue their owner). A Graph is a
// fixed list of Edge values, built once with Define; every derivation off
// it — Adopt, EnsureOwned, Steps, WireRequeue — evaluates those edges in
// the order Define was given, so a Graph's output is deterministic.
//
// # What's derived
//
// Each edge already carries a *resource.Resource, and everything Graph derives
// from an edge comes from that one Resource rather than from anything
// passed to Graph separately:
//
//   - An Owns edge contributes its component.Managed's Ensure() step to
//     (*Graph).EnsureOwned.
//   - A References edge contributes adopt.Adopt(cfg, opts...) to
//     (*Graph).Adopt.
//   - (*Graph).Steps composes both into the full per-reconcile pipeline:
//     every References edge adopted, then every Owns edge reconciled.
//   - A Watches edge contributes no step; it only requeues its owner.
//   - (*Graph).WireRequeue registers add/update/delete handlers once per
//     distinct resource.Cache() among the edges: each handler type-
//     asserts the event object to the cache's kind, runs the same
//     Resource.OwnerIndex().Fn of every edge over that cache that populates
//     the owner reverse-indexes (or the RouteBy function, if given), and
//     calls the supplied enqueue func once per (deduplicated) owner the
//     event's object names. Internally, each event is routed through its
//     own state pipeline run, from a background context.
//
// The load-bearing point is that last one. OwnerIndex().Fn is not
// reimplemented or approximated for routing — it is the exact function
// WireRequeue calls to decide which owner a watch event belongs to, and
// the exact function the Resource's Cache already uses to populate the
// index component.Managed.Ensure and adopt.Adopt query for owned objects.
// Because the index and the router share one Fn, they cannot drift apart:
// there is no second place either side's owner-extraction logic could be
// written down differently. This is what a Graph buys over hand-rolling a
// controller's event handlers, which is otherwise a sizable amount of
// repetitive, easy-to-drift boilerplate per owned or referenced kind.
//
// # What's deliberately not derived
//
// Graph derives pipeline steps and requeue routing from a Resource; it does
// not derive the Resource itself, or anything upstream of it:
//
//   - Watch and cache construction. Owns and References both take an
//     already-built component.Managed or adopt.Config, which in turn wrap
//     an already-built *resource.Resource over an already-built
//     *informers.Cache. Neither Owns, References, nor Graph itself ever
//     calls informers.Watch or resource.New — the caller decides selectors,
//     indices, and client wiring before an Edge ever sees them. Builder (see
//     below) makes that call on the caller's behalf for the common case
//     where an edge's cache needs nothing beyond the owner index, but it is
//     an additive convenience that builds the Resource, not a change to
//     what Owns and References require.
//   - Queue construction. WireRequeue's enqueue parameter is a plain
//     func(types.NamespacedName); Graph has no opinion on whether it closes
//     over a client-go workqueue, a channel, or something else, and never
//     constructs a queue of its own.
//   - Running a controller. Graph has no Start or Run method; it builds
//     steps and registers handlers. Starting caches and workers is the job
//     of the manager package (or the caller).
//
// # Usage
//
// A Graph is typically built once, from every kind one owner object's
// controller touches, and used in two places: WireRequeue at startup to
// route watch events back to the owner queue, and Steps in the reconcile
// handler itself.
//
//	referencedCfg := adopt.New(secrets, ctxOwner, ctxAdoptee, ctxAdoptedSecret)
//
//	managedConfigMap := component.NewManaged(configMaps, ctxOwner,
//	    "example.com/configmap-hash", buildDesiredConfigMap)
//
//	g := graph.Define(
//	    graph.References(referencedCfg),
//	    graph.Owns(managedConfigMap),
//	)
//
//	// At controller startup, route every referenced Secret's and every
//	// owned ConfigMap's watch events back to their owner's queue key.
//	ownerQueue := workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]())
//	if err := g.WireRequeue(func(nn types.NamespacedName) {
//	    ownerQueue.Add(nn.String())
//	}); err != nil {
//	    log.Error(err, "failed to wire graph requeue handlers")
//	}
//
//	// In the reconcile handler for one owner key, adopt every References
//	// edge and reconcile every Owns edge, then mark the key done.
//	state.Run(ctx, state.Sequence(g.Steps(), queue.Done))
//
// # Builder: declaring only conventions and edges
//
// The Usage example above builds each kind's *informers.Cache and
// *resource.Resource explicitly before ever mentioning References or Owns.
// Builder collapses that into the two declarations a straightforward
// controller actually needs — one Conventions, then one Edge per kind —
// by building each edge's Cache and Resource itself, indexed by
// OwnerIndex, from nothing more than a GroupVersionResource and a patch
// constructor (see ExampleNewBuilder):
//
//	b := graph.NewBuilder(set, cluster, client, conv)
//	secrets := b.Resource[*corev1.Secret](secretGVR, newSecretPatch)
//	configMaps := b.Resource[*corev1.ConfigMap](configMapGVR, newConfigMapPatch)
//
//	g := graph.Define(
//	    graph.References(adopt.New(secrets, ctxOwner, ctxAdoptee, ctxAdoptedSecret)),
//	    graph.Owns(component.NewManaged(configMaps, ctxOwner,
//	        "example.com/configmap-hash", buildDesiredConfigMap)),
//	)
//
// Any informers.Option passed after the Conventions to NewBuilder (for
// example informers.WithNamespace) is applied to every cache the Builder
// builds.
//
// Builder.Shared builds one cache for a kind carrying several Conventions'
// owner indexes and returns one Resource per Conventions over it. Edges
// over those Resources share a single WireRequeue handler, so an object
// annotated for the same owner under several Conventions enqueues that
// owner once per event (see ExampleBuilder_Shared).
//
// Nothing above names informers.Watch, resource.New, or either kind's
// Cache — Builder builds and threads them through. A caller that needs a
// namespace, label selector or resync period on one edge's Cache alone
// still builds that edge's Resource explicitly and passes it to References or Owns directly;
// Builder-built and explicitly-built edges compose in the same Graph.
package graph
