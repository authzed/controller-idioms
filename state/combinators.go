package state

import (
	"context"
	"iter"
	"slices"
)

// Items lists the collection shapes ForEach accepts: a slice of T or an
// iter.Seq[T]. The terms are exact, not ~, so a named slice or func type
// must be converted at the call site (e.g. []*Job(jobs)).
type Items[T any] interface {
	[]T | iter.Seq[T]
}

// ForEach builds a sequential sub-pipeline over a slice or iter.Seq of
// items, threading context from one item's step to the next exactly like
// Sequence: item N+1's sub-pipeline runs as the continuation of item N's, so
// later items observe whatever earlier items wrote to context. A terminal
// (nil) returned inside any item's sub-pipeline stops everything downstream
// — the remaining items and whatever follows ForEach in the outer pipeline.
// No items (including a nil slice or Seq) falls through to next, and step
// is never called.
//
// items is evaluated once, at execution time (when the pipeline runs), never
// at construction time — so it may depend on context written by earlier
// steps in the same run. An iter.Seq is collected in full before the first
// item runs, so it must be finite, and a terminal item does not stop it
// being pulled.
//
// T is inferred from either shape:
//
//	state.ForEach(
//	    func(ctx context.Context) []Resource { return resourcesKey.MustValue(ctx) },
//	    func(r Resource) state.NewStep {
//	        return state.Do(func(ctx context.Context) context.Context {
//	            return reconcile(ctx, r)
//	        })
//	    },
//	)
//
//	state.ForEach(
//	    func(ctx context.Context) iter.Seq[*Pod] { return readyPods(podsKey.MustValue(ctx)) },
//	    reconcilePod,
//	)
func ForEach[T any, C Items[T]](items func(context.Context) C, step func(T) NewStep) NewStep {
	return func(next Step) Step {
		return StepFunc(func(ctx context.Context) Step {
			var its []T
			switch c := any(items(ctx)).(type) {
			case []T:
				its = c
			case iter.Seq[T]:
				if c != nil { // a nil Seq is empty, like a nil slice
					its = slices.Collect(c)
				}
			}
			// Fold right-to-left over the continuation, same as Sequence,
			// but only once ctx is known — items(ctx) must run first.
			current := next
			for _, it := range slices.Backward(its) {
				current = step(it)(current)
			}
			return Continue(ctx, current)
		})
	}
}
