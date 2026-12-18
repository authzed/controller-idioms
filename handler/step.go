package handler

import (
	"context"

	"github.com/authzed/controller-idioms/state"
)

// AsStep adapts a handler-style constructor into a state.NewStep, so that
// existing ContextHandler implementations can run inside state pipelines
// during migration.
//
// build receives the pipeline's continuation as a ContextHandler; wire it
// into the handler's Next field (wrap with NewHandler if the field is a
// Handler rather than a ContextHandler):
//
//	state.Sequence(
//	    AsStep(func(next handler.ContextHandler) handler.ContextHandler {
//	        return &MyHandler{Foo: foo, Next: next}
//	    }),
//	    queue.Done,
//	)
//
// If the handler never calls next (it terminated via queue operations),
// the step terminates the pipeline. A handler that returns without calling next
// and without issuing a queue operation also terminates the pipeline with no
// queue side effect, the same as it would in a handler chain. If the handler
// calls next.Handle(ctx), the possibly-modified ctx is threaded to the rest
// of the pipeline.
//
// Caveats: the continuation runs after the handler returns, so any work a
// handler does after calling Next.Handle happens before the downstream
// steps rather than after them. Calling next more than once or from
// another goroutine is unsupported.
func AsStep(build func(next ContextHandler) ContextHandler) state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		var captured context.Context
		called := false
		build(ContextHandlerFunc(func(c context.Context) {
			captured = c
			called = true
		})).Handle(ctx)
		if !called {
			return nil
		}
		return state.Continue(captured, next)
	})
}
