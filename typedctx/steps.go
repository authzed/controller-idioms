package typedctx

import (
	"context"

	"github.com/authzed/controller-idioms/state"
)

// BoxStep allocates the key's Box in context and continues, so that later
// steps (including steps that cannot thread context upward, like
// state.Parallel branches) can fill the value via WithValue and have it
// observed downstream. BoxBuilder offers the same behavior for handler
// chains.
//
//	state.Sequence(
//	    ctxDeployments.BoxStep(),
//	    state.Parallel(fillDeployments, fillJobs),
//	    readResults,
//	)
func (k *BoxedKey[V]) BoxStep() state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		return state.Continue(k.WithBox(ctx), next)
	})
}
