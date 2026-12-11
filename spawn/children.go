package spawn

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/controller-idioms/hash"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// Child is a running child controller's lifecycle. An implementation wraps
// whatever runtime the caller uses to actually run a child -- for example a
// manager.Controller started via manager.Manager.Go and stopped via Cancel
// -- so spawn stays minimal enough for any runtime to satisfy it; it
// deliberately does not import manager.
type Child interface {
	// Stop stops the child and waits for it to return, or for ctx to end,
	// whichever comes first. It must be idempotent: Teardown may call it on
	// an entry Ensure is also in the middle of replacing.
	Stop(context.Context)
}

// Children ensures that exactly one child controller runs per owner, the way
// component.Managed ensures a kube object exists: Ensure starts a child when
// none is running, restarts it when its spec changes, and otherwise leaves
// it alone; Teardown stops it. Build one with NewChildren.
//
// WithHasher changes the Children in place and returns it, as Kubernetes
// apply configurations do. Call it before building steps from the Children
// (Ensure, Teardown, EnsureAll). The steps read the Children on every pass,
// so changing it once they run is not safe.
type Children[S any] struct {
	owner    typedctx.MustValueContext[types.NamespacedName]
	registry *Registry
	spec     func(context.Context) (S, error)
	start    func(context.Context, S) (Child, error)
	hasher   hash.ObjectHasher
}

// NewChildren returns a Children that runs one child per owner. It panics if
// any argument is nil.
//
// owner supplies the namespaced name Ensure and Teardown track running
// children under.
//
// registry records which child is running for each owner. Several Children
// may share one Registry: its entries are keyed by the *Children pointer and
// the owner (see Registry). Build a Children once and reuse it across
// passes; a Children built per pass starts a new child each pass that
// Teardown can't stop.
//
// spec derives the child's desired spec from the reconcile context. An error
// stops the pipeline immediately; see Ensure's doc for how it routes.
//
// start launches a child for a spec. Ensure calls it only when no child is
// running for the owner, or when the running child's recorded hash differs
// from the hash of spec's result -- after the old child has already been
// stopped and its entry removed. registry records the new child only once
// start succeeds. ctx is the reconcile pass's context, which ends with the
// pass: a child must not be cancelled by it (Go detaches from it).
func NewChildren[S any](
	owner typedctx.MustValueContext[types.NamespacedName],
	registry *Registry,
	spec func(context.Context) (S, error),
	start func(context.Context, S) (Child, error),
) *Children[S] {
	switch {
	case owner == nil:
		panic("spawn.NewChildren: nil owner")
	case registry == nil:
		panic("spawn.NewChildren: nil registry")
	case spec == nil:
		panic("spawn.NewChildren: nil spec")
	case start == nil:
		panic("spawn.NewChildren: nil start")
	}
	return &Children[S]{owner: owner, registry: registry, spec: spec, start: start}
}

// WithHasher sets the hasher that hashes spec's result and compares recorded
// hashes for equality. Without one, hash.NewObjectHash() is used, matching
// component.Managed's default.
func (c *Children[S]) WithHasher(hasher hash.ObjectHasher) *Children[S] {
	c.hasher = hasher
	return c
}

// hasherFor returns the hasher set by WithHasher, otherwise
// hash.NewObjectHash().
func (c *Children[S]) hasherFor() hash.ObjectHasher {
	if c.hasher != nil {
		return c.hasher
	}
	return hash.NewObjectHash()
}

// apiStatusError is an error carrying a Kubernetes API status. errors.AsType
// needs an error type, which apierrors.APIStatus alone is not.
type apiStatusError interface {
	error
	apierrors.APIStatus
}

// requeueForErr routes err the way component.Managed.Build's errors route:
// a Kubernetes API status error requeues via RequeueAPIErr (which never
// marks the key done: after the server's suggested delay, else
// rate-limited); any other error requeues via RequeueErr.
func requeueForErr(ctx context.Context, ops queue.OperationsContext, err error) {
	if _, ok := errors.AsType[apiStatusError](err); ok {
		ops.RequeueAPIErr(ctx, err)
		return
	}
	ops.RequeueErr(ctx, err)
}

// Ensure starts, restarts, or leaves alone the child running for the owner.
//
//	state.Sequence(
//	    children.Ensure(),
//	    // ... rest of the pipeline runs once the child is reconciled
//	)
//
// A spec error stops the pipeline immediately: an API status error requeues
// via RequeueAPIErr, any other error via RequeueErr. Otherwise the spec is
// hashed with the hasher (see WithHasher):
//
//   - No child recorded for the owner: start is called, and the child is
//     recorded under the spec's hash once start succeeds.
//   - A child is recorded and its hash matches: nothing happens; the
//     pipeline continues.
//   - A child is recorded and its hash differs: the old child is stopped
//     (Stop waits for it to return, or for ctx to end) and its entry
//     removed, then start is called as above.
//
// A start error also stops the pipeline immediately, routed the same way. No
// registry entry is left behind: when start is replacing a child, the old
// entry was already removed before start ran, so a failed replacement
// leaves no child running rather than a stale entry pointing at a stopped
// one -- the next reconcile's Ensure sees no child recorded and retries
// start from scratch.
//
// On every non-erroring path, Ensure continues the pipeline.
//
// Same-owner Ensure and Teardown calls serialize inside the Registry, so
// callers need no external coordination beyond that.
func (c *Children[S]) Ensure() state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		if err := c.ensure(ctx); err != nil {
			requeueForErr(ctx, queue.NewQueueOperationsCtx(), err)
			return nil
		}
		return state.Continue(ctx, next)
	})
}

// ensure is Ensure without the queue: the spec or start error, if any.
func (c *Children[S]) ensure(ctx context.Context) error {
	owner := c.owner.MustValue(ctx)

	spec, err := c.spec(ctx)
	if err != nil {
		return err
	}

	hasher := c.hasherFor()
	specHash := hasher.Hash(spec)

	var startErr error
	c.registry.withOwner(c, owner, func(o ownerOps) {
		if existing, ok := o.get(); ok {
			if hasher.Equal(existing.hash, specHash) {
				return
			}
			existing.child.Stop(ctx)
			o.remove()
		}

		child, err := c.start(ctx, spec)
		if err != nil {
			startErr = err
			return
		}
		o.set(child, specHash)
	})
	return startErr
}

// EnsureAll ensures several Children of one owner, each on its own: a child
// whose spec or start fails does not keep the ones after it from starting.
// Each is ensured in order, as Ensure would. If every one succeeds, the
// pipeline continues. Otherwise, once all have been attempted, the failures
// are joined (errors.Join) and routed once, as Ensure routes one error, and
// the pipeline stops: the queue operation comes after the last start, so no
// start runs on a pass the requeue has already ended.
//
//	state.Sequence(
//	    spawn.EnsureAll(clusters, backups, caches),
//	    // ... runs once every child is reconciled
//	)
//
// A failed child leaves no registry entry, so the next pass retries only
// it; the running ones are left alone.
func EnsureAll[S any](cs ...*Children[S]) state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		var errs []error
		for _, c := range cs {
			if err := c.ensure(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		switch len(errs) {
		case 0:
			return state.Continue(ctx, next)
		case 1:
			requeueForErr(ctx, queue.NewQueueOperationsCtx(), errs[0])
		default:
			requeueForErr(ctx, queue.NewQueueOperationsCtx(), errors.Join(errs...))
		}
		return nil
	})
}

// Teardown stops the child running for the owner, if any, and removes its
// registry entry. It's meant to be composed as one of finalizer.Finalize's
// teardown steps, so a finalizer isn't removed until the child this
// Children started has stopped:
//
//	cleanup := finalizer.New[*v1.MyObject](client, gvr, gvk, "example.com/cleanup")
//	state.Sequence(
//	    finalizer.Finalize(ctxObject, cleanup.Remove,
//	        children.Teardown(),
//	    ),
//	    // ...
//	)
//
// Unlike component.Managed.Teardown, Teardown does not requeue-and-recheck:
// Child.Stop waits for the child to return, or for ctx to end, so once it
// returns on a live ctx the child is actually gone, not merely asked to go.
// Teardown continues the pipeline in the same pass, immediately after
// removing the entry. No child recorded for the owner: Teardown continues
// without doing anything.
func (c *Children[S]) Teardown() state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		owner := c.owner.MustValue(ctx)

		c.registry.withOwner(c, owner, func(o ownerOps) {
			if existing, ok := o.get(); ok {
				existing.child.Stop(ctx)
				o.remove()
			}
		})

		return state.Continue(ctx, next)
	})
}
