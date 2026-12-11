//go:build dsk

// Package dsk takes the timing out of controller tests: controller bugs hide
// in the order and timing of watch events, and a test that waits for real
// informers can neither choose that order nor know when the controller is
// done. DSK, a deterministic simulated Kubernetes, wraps a controller's
// clients, informers and work queues and holds every watch event until the
// test calls Tick or Flush. The test controls exactly what the controller
// sees, Tick returns once the reconciles it caused have finished, and
// IsSteady says when nothing more will happen.
//
// TestExample_TickUntilSteady, in example_test.go, is the place to start: a
// controller gives each Widget a ConfigMap, and the test asserts that a new
// Widget settles within two ticks. TestExample_BufferAndFlush delivers two
// events in both orders, then steps through the rest with Step and checks
// IsSteady. TestExample_WrapInformer shows Tick waiting for the event
// handlers of an informers.Set. TestExample_Advance runs a controller that
// requeues every five minutes inside a testing/synctest bubble: NextRequeue
// reports the first requeue, and Advance runs twelve minutes of virtual time
// at once, with each pass at its deadline. TestExample_InjectFault fails a
// status write once with InjectFault, and the controller retries and
// converges. TestExample_Partition cuts one of two named clusters off with
// Partition: its requests fail and its events are held, then delivered in
// order after RemoveFault. The package README walks through them.
//
// All DSK types and functions are only available when compiled with -tags dsk.
// Importing this package without the build tag produces a build error because
// all source files carry the tag. Test files that import dsk must also carry
// the build tag.
//
// # Known limits
//
//   - Tick credits each delivered event to the handlers registered for its
//     watch's key: cluster (see InCluster), GVR, namespace and label
//     selector. Two live watches on one cluster with the same key (two
//     informer factories with the same tweak, or a raw Watch beside an
//     informer with the same selector) credit those handlers twice per write,
//     and Tick may wait for handler calls that never come. DSK logs when this
//     happens. An informers.Set shares one watch between Watch calls
//     only when their cluster, GVR, namespace, selector.String(), resync
//     period and type parameter K all match. Two Watch calls on one GVR that
//     differ in K or resync, or whose selectors are equal but print
//     differently, open two watches with the same DSK key and hit this limit.
//   - Over HTTP (DynamicFromConfig, TypedFromConfig) DSK does not detect
//     no-op writes. A real cluster sends no watch event for a write that
//     changes nothing, but DSK still expects one. Tick, Buffer and Step then
//     wait for it until the wait budget (WithWaitBudget) runs out, and call
//     tb.Fatal. Use a fake client built with fake.WithAPIServerSemantics to
//     test no-op writes.
//   - Over HTTP, DSK takes a PUT's labels from the request body, which holds
//     the new labels. A PUT that takes an object out of a selector watch's
//     selector sends that watch a DELETED event, but DSK does not count the
//     watch, so Tick does not wait for the event. The event is still buffered
//     if it arrives, and a later Tick delivers it.
//   - A watch that closes gives up the events writes still owe it, so Tick
//     does not wait for them. On a fake client these are the events left
//     unread in the watch. Over HTTP DSK cannot see what the server sent
//     before the watch closed, so an event still on its way stays owed, and
//     Tick, Buffer and Step wait for it until the wait budget runs out.
//   - Field selectors are not part of the watch key, and fake watches are not
//     filtered by them.
//   - A label-selector watch on a fake client lists the tracker for its
//     initial objects. It needs the resource's kind, from an earlier List of
//     the resource or from client-go's scheme. Without one (and DSK logs this),
//     a change that takes a pre-existing object out of the selector sends the
//     watch nothing, and Tick does not wait for it.
package dsk
