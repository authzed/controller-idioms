package resource

import (
	"context"

	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// fetchOptions holds the options collected from a Fetch call's FetchOption
// arguments.
type fetchOptions struct {
	requeueIfMissing  bool
	continueIfMissing bool
}

// FetchOption configures Fetch's behavior when the object it looks up isn't
// in the cache.
type FetchOption func(*fetchOptions)

// RequeueIfMissing changes Fetch's behavior when the object cannot be found
// in the cache: instead of calling queue.NewQueueOperationsCtx().Done and
// terminating, Fetch calls queue.NewQueueOperationsCtx().Requeue and
// terminates. Use this when the object's absence should be polled for —
// for example, when it isn't (or can't be) routed through the same watch
// that would otherwise requeue this pipeline's owner once the object
// arrives. Requeue is rate-limited, so the polling backs off exponentially
// while the object stays missing.
func RequeueIfMissing() FetchOption {
	return func(o *fetchOptions) {
		o.requeueIfMissing = true
	}
}

// ContinueIfMissing changes Fetch's behavior when the object cannot be found
// in the cache: instead of terminating the pipeline, Fetch continues to the
// next step without setting into. Downstream steps must guard any use of
// into with state.When (or an equivalent check) to distinguish a value that
// was never set from one that was.
func ContinueIfMissing() FetchOption {
	return func(o *fetchOptions) {
		o.continueIfMissing = true
	}
}

// Fetch looks an object up by types.NamespacedName in a cache, stashes it
// in the context for downstream steps, and decides what to do when it
// isn't there.
//
// Fetch reads nn and calls b.GetFromCache(nn). On a cache hit, it sets into
// to the found object and continues to the next step. On a cache miss, its
// behavior depends on opts:
//
//   - by default, it calls queue.NewQueueOperationsCtx().Done and
//     terminates the pipeline. This is correct when the missing object is
//     watched and routed to this pipeline's owner — its eventual arrival
//     produces a watch event that requeues the owner on its own, so there is
//     nothing more for this pass to do.
//   - RequeueIfMissing calls queue.NewQueueOperationsCtx().Requeue instead
//     of Done, and still terminates. Use this when the object's arrival
//     won't otherwise requeue this pipeline — polling, which backs off
//     while the object stays missing, is the only way to notice it later.
//   - ContinueIfMissing continues to the next step without calling either
//     queue operation and without setting into — downstream steps must guard
//     any use of into with state.When (or an equivalent check).
//
// RequeueIfMissing and ContinueIfMissing are mutually exclusive; if both are
// passed, ContinueIfMissing takes precedence.
//
// The object set into into is shared with the informer cache and must not be
// modified; deep-copy before mutating.
func Fetch[K informers.Object, A Adoptable[A]](
	b *Resource[K, A],
	nn typedctx.MustValueContext[types.NamespacedName],
	into ctxkey.ContextSet[K],
	opts ...FetchOption,
) state.NewStep {
	var o fetchOptions
	for _, opt := range opts {
		opt(&o)
	}

	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		key := nn.MustValue(ctx)

		obj, hit := b.GetFromCache(key)
		if hit {
			ctx = into.Set(ctx, obj)
			return state.Continue(ctx, next)
		}

		if o.continueIfMissing {
			return state.Continue(ctx, next)
		}

		ops := queue.NewQueueOperationsCtx()
		if o.requeueIfMissing {
			ops.Requeue(ctx)
			return nil
		}
		ops.Done(ctx)
		return nil
	})
}
