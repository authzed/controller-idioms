// Package spawn is for a controller that runs another controller per object
// it reconciles -- one per region, tenant or cluster -- and would otherwise
// hand-roll starting each one when its owner appears, restarting it when the
// owner's spec changes, and stopping it when the owner goes away. Reach for
// it when the per-owner work isn't a step in a pass but a controller of its
// own, with its own watches and queue, such as one that watches a remote
// cluster the owner names.
//
// Example shows the idea: a child for owner "a" starts on the first pass, is
// left alone while its spec stays the same, is restarted when the spec
// changes, and is stopped by Teardown. ExampleEnsureAll shows that one child
// failing to start does not keep its siblings from starting.
//
// Getting that lifecycle right by hand means tracking which child is running
// where, noticing when its desired spec has drifted, and making sure a child
// is actually stopped before its replacement starts -- easy to get subtly
// wrong under retries and concurrent reconciles. A child also outlives the
// pass that started it, so the pass's context cannot own it. Children[S]
// carries that bookkeeping once: Ensure starts a child when Registry has
// none for this Children and owner, restarts it when the hash of the spec
// changes, and otherwise leaves it running; Teardown stops it and clears the
// entry.
// In statechart terms, a child is an activity scoped to its owner's
// lifetime.
//
// Ensure and Teardown are ordinary state.NewStep values, so they compose
// into a pipeline the same way component.Managed's do:
//
//	children := spawn.NewChildren(ctxOwner, spawn.NewRegistry(), buildSpec, startChild)
//
//	state.Sequence(
//	    children.Ensure(),
//	    // ... rest of the pipeline runs once the child is reconciled
//	)
//
//	cleanup := finalizer.New[*v1.MyObject](client, gvr, gvk, "example.com/cleanup")
//	state.Sequence(
//	    finalizer.Finalize(ctxObject, cleanup.Remove,
//	        children.Teardown(),
//	    ),
//	    // ...
//	)
//
// When a child builds its own caches from an informers.Set, Teardown's stop
// leaves nothing behind to leak: closing the last Cache a child holds over a
// shared informer decrements its refcount, and the informer itself stops
// once every Cache sharing it has been closed (see the informers package
// doc). A child that shuts down its caches on Stop cleans up exactly the
// resources it opened, no matter how many other children share the same
// underlying informers.
//
// # Children in the same process
//
// Go runs a child in a goroutine. Its Run takes a scope of the parent's
// informers.Set, so it shares the parent's informers, and closes that scope
// on the way out, so its handlers go with it:
//
//	children := spawn.NewChildren(ctxOwner, registry, buildSpec,
//	    func(ctx context.Context, s MySpec) (spawn.Child, error) {
//	        return spawn.Go(ctx, func(ctx context.Context) {
//	            scope := parentSet.Scope()
//	            defer scope.Close()
//	            runChild(ctx, scope, s) // returns once its queue has drained
//	        }), nil
//	    })
//
// The ctx the start func receives is the reconcile pass's, which ends with the pass;
// Go keeps its values but not its cancellation, so the child runs until
// Teardown, a restart, or Registry.StopAll when the controller shuts down.
//
// runChild depends only on its spec and the Set it is given. To run the same
// child in a process of its own, call it there with a fresh informers.NewSet.
package spawn
