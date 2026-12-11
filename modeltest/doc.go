// Package modeltest finds the controller bugs that show up only after some
// sequence of cluster changes nobody thought to script: a pass that stops
// settling, writes again once settled, or breaks a domain invariant after
// someone deletes or edits what it owns. It uses property-based testing
// (pgregory.net/rapid) to draw those sequences and shrink a failing one to
// the shortest that still fails.
//
// TestExample_Check in example_test.go is the lead example: a Widget's
// ConfigMap, checked across random deletes and edits of it.
//
// An ordinary pipeline test drives one scenario: seed the cluster, run the
// pipeline, assert the outcome. Check inverts that: you describe the
// cluster mutations that can happen (Operations), and rapid generates
// random interleavings of those mutations with reconcile passes, checking
// after every step that the pipeline still satisfies the properties every
// well-behaved controller pipeline owes its caller:
//
//   - Convergence: from any reachable cluster state, repeated reconciles
//     arrive at a pass that performs no writes and terminates via
//     queue.Done, within MaxReconcilesToConverge passes. With
//     Config.AllowRequeueAfter, a lone RequeueAfter also counts, for
//     controllers that wait on a clock.
//   - Idempotency: once converged, one more reconcile performs zero
//     writes -- reconciling a settled world is a no-op.
//   - CacheImmutability: no reconcile mutates an object in an informer
//     cache in place -- cached objects are shared (see
//     informers.Cache.Get and List) and must be deep-copied before
//     writing.
//
// These are not properties of your business logic; they are the contracts
// the library's idioms (component.Managed, resource.Resource, the queue
// handlers) are built to uphold. Model-checking verifies mechanically that
// your composition of those idioms still upholds them.
//
// # Usage
//
// Give Check a Config: NewFixture builds an idiomtest.Fixture, Steps builds
// the pass against it, and Operations names the ways the cluster can change
// ("delete-settings", "strip-hash"). TestExample_Check shows all three.
//
// Each rapid run builds a fresh fixture and pipeline, then interleaves
// drawn operations with invariant checks; each invariant check first
// drives the pipeline to quiescence, so operations always act on a
// converged world and invariants always judge one.
//
// # Interleaved operations
//
// Real clusters change while a controller is mid-way to convergence. Set
// Config.Interleave to model that: Check then draws two more actions,
// "reconcile" (one reconcile pass, no checks) and "settle" (drive to
// quiescence and check every invariant), alongside the operations, so an
// operation can land between single passes and see a half-reconciled
// cluster. Invariants are no longer checked after every action, but always
// once after the drawn sequence ends, so every run's final state is judged.
//
// Every reconcile pass first waits for the fixture's caches to catch up with
// the live cluster (see idiomtest.Fixture.SettleCaches), for at most
// Config.SettleTimeout (default 2s).
//
// # Writing Operations
//
// Operations mutate the cluster through f.Client() -- they play the role
// of users, other controllers, and infrastructure failures. Good
// operations are small and independent: corrupt one field, delete one
// object, flip one label. Tolerate not-found errors (an earlier operation
// may have deleted the object) and draw from T inside an operation when a
// single mutation has interesting variants. Failure injection composes too:
// an operation may call f.FailNext to make the next matching client call
// fail, checking the pipeline requeues rather than wedges.
//
// Operations see T, not *rapid.T, so they don't import rapid themselves.
// Check always runs on rapid.
//
// # Custom invariants
//
// Config.Invariants appends to the builtin set. A custom invariant sees
// the fixture after convergence, so it can assert domain truths that
// should hold in any settled state ("the Service's selector always matches
// the Deployment's labels"), not just after one scripted scenario.
// The builtin invariants are not exported: they drive the pipeline Check
// built for the fixture, so they work only inside Check. Tune them through
// Config (MaxReconcilesToConverge, AllowRequeueAfter).
//
// # Counterexamples
//
// When an invariant fails, rapid shrinks the failing operation sequence to
// the shortest one that still fails and prints its drawn actions, such as
// `draw action: "delete-settings"` followed by the failed invariant's name
// and error. It also writes a failfile under testdata/rapid, and prints a
// seed, either of which replays the same draws.
//
// Bound the search effort with the standard rapid flags (-rapid.checks,
// -rapid.steps) or their environment variables (RAPID_CHECKS,
// RAPID_STEPS).
package modeltest
