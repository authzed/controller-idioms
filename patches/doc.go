// Package patches lets users change one field of an object your controller
// generates without forking the controller: a small, generic Patch type plus
// an Apply/Build pair apply their JSON 6902 or strategic merge patches, by
// kind, to the generated object. A patch travels as data -- typically a field
// on a custom resource -- so an operator edits a CR instead of shipping a
// patched controller image.
//
// The Example function shows the idea: a generated Deployment and a user
// patch that sets its replicas to 5. ExampleBuild wraps a build function so
// every object it builds gets the patches.
//
// # Kind matching
//
// A patch applies to generated objects whose own Kind equals Patch.Kind,
// or to every kind when Patch.Kind is "*". A patch for a kind the
// controller doesn't generate, or with a misspelled kind, is skipped
// silently: it is not an error and is not counted in Apply's applied count.
//
// # Strategic merge, JSON 6902 and SchemaLookup
//
// A Patch's Patch field with an "op" field is a single JSON 6902 operation
// (one object, not an array). Anything else is a strategic merge fragment.
// Strategic merge needs field-level merge metadata (patchStrategy and
// patchMergeKey) to know, for example, that a container list should be
// merged by name; that metadata lives in the Kubernetes OpenAPI schema,
// which a SchemaLookup supplies (kubectl's openapi.Resources satisfies it).
// With a nil SchemaLookup, or a lookup miss, the patch still applies, but
// list-typed fields are replaced wholesale instead of merged by key.
//
// # Trust model
//
// Patches are arbitrary, unvalidated data, usually a field on a custom
// resource. They are applied to the built object before the controller's
// own server-side apply, so they run with the controller's privileges and
// under its field manager. Whoever can write the patch field can therefore
// change any field of any matching generated kind ("*" reaches every kind),
// including images, security contexts, and the controller's own labels and
// annotations. Grant write access to that field accordingly.
//
// A patch that fails to decode or apply makes Build return an error, so the
// pass requeues. Apply applies the patches that work, returns its
// best-effort output, and reports the failures as one aggregated error.
//
// # Migrating from a hand-rolled patch type
//
// Patch serializes as {"kind": ..., "patch": ...}. A CRD that already has
// a hand-rolled patch type of that shape can alias Patch instead of
// converting between the two, and its stored objects still decode:
//
//	type Patch = patches.Patch
//
// # Removal semantics
//
// Build decorates a build function (typically the one passed to
// component.NewManaged) so that patches are applied to the object it builds before
// the result goes anywhere near the API server. Patched fields end up
// owned by the same field manager as the rest of the built object --
// there is no separate "user patches" manager -- because Build's output is
// exactly what the calling pipeline sends through its own server-side
// apply. That single-manager, single-write design is what makes removing
// a patch behave the way an operator expects: once a patch is gone from
// the []Patch a controller's patchesFrom callback returns, the very next
// build simply omits the fields that patch used to add or change, and the
// controller's own server-side apply prunes those fields from the live
// object in that same apply request. There is no second, separately-owned
// write to reconcile and no race between a patch's removal and whatever
// last wrote those fields -- add, change, and remove all go through the
// one apply call the controller was already making.
//
// # Why one field manager
//
// Giving each patch its own field manager would take N+1 non-atomic apply
// requests per pass, since server-side apply has no multi-manager batch.
// The live object would pass through intermediate states, such as a
// briefly reverted pod template that triggers a spurious rollout, and the
// result couldn't be staged with a single dry-run. Build's pre-merge
// avoids all of that with one write.
//
// # Usage
//
// Build's canonical use is wrapping the build function of a
// component.Managed pipeline step, so patches are folded into the object before
// component.Managed.Ensure ever sees it:
//
//	buildConfigMap := func(ctx context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
//	    return applycorev1.ConfigMap(name, namespace).
//	        WithData(map[string]string{"key": "value"}), nil
//	}
//
//	patchesFrom := func(ctx context.Context) []patches.Patch {
//	    return ctxOwnerCR.MustValue(ctx).Spec.Patches
//	}
//
//	managed := component.NewManaged(configMaps, ctxOwner, "example.com/configmap-hash",
//	    patches.Build(buildConfigMap, patchesFrom, schemas))
//
// schemas is a SchemaLookup -- kubectl's openapi.Resources satisfies it
// structurally, so a caller that already has one (e.g. from a discovery
// client) can pass it directly without this package importing
// k8s.io/kubectl at all. schemas may be nil if the controller only expects
// JSON6902 patches, which need no merge metadata.
package patches
