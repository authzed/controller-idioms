package handler_test

import (
	"context"
	"fmt"
	"time"

	"github.com/authzed/controller-idioms/handler"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// ---- v1 code, unchanged ----

// ctxReplicas is a v1 context key.
var ctxReplicas = typedctx.WithDefault[int](0)

// scaleHandler is a v1 handler: it does its work and calls Next with the
// context it built.
type scaleHandler struct {
	Next handler.Handler
}

func (h *scaleHandler) Handle(ctx context.Context) {
	fmt.Println("v1 scaleHandler: replicas = 3")
	h.Next.Handle(ctxReplicas.WithValue(ctx, 3))
}

// ---- v2 code ----

// A pass moves to v2 one handler at a time. Here the steps on each side are
// v2, and the middle is the v1 scaleHandler, run as it is by AsStep. AsStep
// hands the handler the rest of the pass as its Next, so what the handler
// puts in the context reaches the v2 steps after it.
func Example() {
	pass := state.Sequence(
		state.Do(func(ctx context.Context) context.Context {
			fmt.Println("v2 step: before")
			return ctx
		}),
		handler.AsStep(func(next handler.ContextHandler) handler.ContextHandler {
			return &scaleHandler{Next: handler.NewHandler(next, "next")}
		}),
		state.Do(func(ctx context.Context) context.Context {
			fmt.Println("v2 step: after, replicas =", ctxReplicas.MustValue(ctx))
			return ctx
		}),
	)

	state.Run(context.Background(), pass)

	// Output:
	// v2 step: before
	// v1 scaleHandler: replicas = 3
	// v2 step: after, replicas = 3
}

// pausedHandler is a v1 handler that ends the pass: it marks the key done
// and never calls Next.
type pausedHandler struct {
	Next handler.Handler
}

func (h *pausedHandler) Handle(ctx context.Context) {
	fmt.Println("v1 pausedHandler: paused, not calling Next")
	queue.NewQueueOperationsCtx().Done(ctx)
}

// A v1 handler that does not call Next ends the pass, as it ends a v1
// handler chain. The v2 steps after it do not run.
func ExampleAsStep() {
	pass := state.Sequence(
		handler.AsStep(func(next handler.ContextHandler) handler.ContextHandler {
			return &pausedHandler{Next: handler.NewHandler(next, "next")}
		}),
		state.Do(func(ctx context.Context) context.Context {
			fmt.Println("v2 step: not reached")
			return ctx
		}),
	)

	q := queue.NewOperations(
		func() { fmt.Println("queue: done") },
		func(time.Duration) { fmt.Println("queue: requeue") },
		func() {},
	)
	state.Run(queue.NewQueueOperationsCtx().WithValue(context.Background(), q), pass)

	// Output:
	// v1 pausedHandler: paused, not calling Next
	// queue: done
}
