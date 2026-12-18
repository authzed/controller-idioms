// Package fake is a dynamic client for tests that applies and patches the
// way a real API server does, so code that passes against it also works in
// a cluster.
//
// The Example shows a key added by a plain Update surviving the next
// server-side apply. Example_applyIsAnAction shows an apply recorded in
// Actions and failed by a reactor, Example_strategicMergePatch a strategic
// merge patch merging owner references by key, and
// ExampleWithCRDs_strategicMergePatch the 415 a CRD resource gives a
// strategic merge patch.
//
// WithAPIServerSemantics adds the bookkeeping a real API server does on
// every write. ExampleWithAPIServerSemantics shows a stale update refused
// with a Conflict, ExampleWithAPIServerSemantics_finalizers a finalizer
// holding a deleted object, and ExampleWithAPIServerSemantics_generation
// the generation counting spec changes only, with status split off.
//
// NewClient builds a client from a scheme and options: WithCRDs and
// WithCRDBytes register CRDs, WithObjects seeds objects, and
// WithCustomGVRMappings names list kinds the scheme cannot derive.
package fake
