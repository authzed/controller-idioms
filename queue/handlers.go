// Package queue provides helpers for working with client-go's `workqueues` and control flow handlers.
//
// This file provides handlers that integrate with the state package to provide clean
// control flow patterns for controllers. Instead of manually calling queue operations
// and returning, controllers can now use:
//
//	return queue.Done()
//	return queue.Requeue()
//	return queue.RequeueAfter(5 * time.Second)
//	return queue.RequeueErr(err)
//
// These handlers automatically call the appropriate queue operations and terminate
// the handler pipeline by returning nil.
//
// # Error Propagation Pattern
//
// Errors in this system are communicated via:
//
//  1. **Context Cancellation**: ctx.Err() is checked by Continue() and parallel execution.
//     When context is cancelled, the pipeline stops (unless WithErrorHandler is set).
//
//  2. **Explicit Error Handlers**: queue.RequeueErr(err) and queue.RequeueAPIErr(err)
//     take an explicit error and pass it to the queue for retry logic.
//
//  3. **Context Values**: Steps can store errors in context using typedctx.Box or
//     context.WithValue, then check them in subsequent steps or OnError handlers.
//
//  4. **Decision-based Error Handling**: Use Decision() to branch based on whether
//     an error occurred, or handle errors inline:
//
//     riskyOperation := state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
//     result, err := doSomethingRisky()
//     if err != nil {
//     return state.Exit(ctx, queue.RequeueErr(err))  // Handle error inline
//     }
//     // Store result and continue
//     ctx = context.WithValue(ctx, "result", result)
//     return state.Continue(ctx, next)
//     })
//
// Or with Decision for conditional logic:
//
//	Sequence(
//	    validateInput,
//	    Decision(
//	        func(ctx context.Context) bool { return isValid(ctx) },
//	        continueProcessing,
//	        queue.RequeueErr(fmt.Errorf("validation failed")),
//	    ),
//	)
package queue

import (
	"context"
	"time"

	"github.com/authzed/controller-idioms/state"
)

// Done is a handler that marks the current queue key as finished and terminates the pipeline.
// This is equivalent to calling queue.NewQueueOperationsCtx().Done(ctx) and returning.
//
// Usage:
//
//	pipeline := state.Sequence(
//	  validateInput,
//	  processResource,
//	  queue.Done, // Stop here - processing complete
//	)
var Done = state.Named("Done", state.NewTerminalStepFunc(func(ctx context.Context) {
	NewQueueOperationsCtx().Done(ctx)
}))

// Requeue is a handler that requeues the current key rate-limited and terminates the pipeline.
// Consecutive requeues of the same key back off exponentially; to poll at a
// fixed interval, use RequeueAfter.
// This is equivalent to calling queue.NewQueueOperationsCtx().Requeue(ctx) and returning.
//
// Usage:
//
//	pipeline := state.Decision(
//	  resourceReady,
//	  continueProcessing,
//	  queue.Requeue, // Not ready - try again, backing off
//	)
var Requeue = state.Named("Requeue", state.NewTerminalStepFunc(func(ctx context.Context) {
	NewQueueOperationsCtx().Requeue(ctx)
}))

// RequeueAfter creates a handler that requeues the current key after the specified duration
// and terminates the pipeline.
// This is equivalent to calling queue.NewQueueOperationsCtx().RequeueAfter(ctx, duration) and returning.
//
// Usage:
//
//	pipeline := state.Decision(
//	  resourceReady,
//	  continueProcessing,
//	  queue.RequeueAfter(30 * time.Second), // Not ready - try again in 30s
//	)
func RequeueAfter(duration time.Duration) state.NewStep {
	return state.NewTerminalStepFunc(func(ctx context.Context) {
		NewQueueOperationsCtx().RequeueAfter(ctx, duration)
	})
}

// RequeueErr creates a handler that records an error and requeues the current key rate-limited,
// then terminates the pipeline.
// This is equivalent to calling queue.NewQueueOperationsCtx().RequeueErr(ctx, err) and returning.
//
// Usage - return directly from within a step when error occurs:
//
//	validateInput := state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
//	    obj := getObjectFromContext(ctx)
//	    if err := validate(obj); err != nil {
//	        return state.Exit(ctx, queue.RequeueErr(fmt.Errorf("validation failed: %w", err)))
//	    }
//	    return state.Continue(ctx, next)
//	})
//
// Or use in Decision branches when the error is known statically:
//
//	state.Decision(
//	    inputValid,
//	    continueProcessing,
//	    queue.RequeueErr(fmt.Errorf("validation failed")), // Error known at composition time
//	)
func RequeueErr(err error) state.NewStep {
	return state.NewTerminalStepFunc(func(ctx context.Context) {
		NewQueueOperationsCtx().RequeueErr(ctx, err)
	})
}

// RequeueAPIErr creates a handler that handles API errors with appropriate retry logic
// and terminates the pipeline.
// This checks if the error contains retry information from the API server and requeues
// accordingly, equivalent to calling queue.NewQueueOperationsCtx().RequeueAPIErr(ctx, err).
// It requeues after the server's suggested delay if there is one and
// rate-limited otherwise; it never marks the key done.
//
// Usage - return directly from within a step when error occurs:
//
//	callKubernetesAPI := state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
//	    result, err := clientset.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
//	    if err != nil {
//	        return state.Exit(ctx, queue.RequeueAPIErr(err)) // execute inline, terminating the pipeline
//	    }
//	    // Store result in context and continue
//	    ctx = context.WithValue(ctx, "deployment", result)
//	    return state.Continue(ctx, next)
//	})
//
// This pattern keeps errors local to where they occur, avoiding the need to store
// errors in context or check them in Decision branches.
func RequeueAPIErr(err error) state.NewStep {
	return state.NewTerminalStepFunc(func(ctx context.Context) {
		NewQueueOperationsCtx().RequeueAPIErr(ctx, err)
	})
}
