package state_test

import (
	"context"
	"fmt"
	"iter"
	"slices"

	"github.com/authzed/controller-idioms/state"
)

// A pass reads top to bottom. validate is the only step that can end it
// early, and it says so with state.Exit where it makes the decision.
//
// The steps print nothing themselves: trace, registered once as ambient
// middleware, prints each state as it ends. The names come from the
// functions the steps were built from.
func Example() {
	pass := state.Sequence(
		state.Do(fetch),
		state.NewStepFunc(validate),
		state.Do(apply),
	)

	for _, w := range []widget{{name: "good", valid: true}, {name: "bad"}} {
		fmt.Println("==", w.name)
		ctx := state.WithAmbientMiddleware(withWidget(context.Background(), w), trace)
		state.Run(ctx, pass)
	}

	// Output:
	// == good
	// fetch continued
	// validate continued
	// apply continued
	// == bad
	// fetch continued
	// done: invalid
	// invalid terminated
	// validate terminated
}

// trace prints the name of each state and how it ended.
var trace = state.Compose(
	state.Before(state.WithStepNameCapture),
	state.AfterOutcome(func(ctx context.Context, out state.Outcome) context.Context {
		fmt.Println(state.CapturedStepName(ctx), out.Kind)
		return ctx
	}),
)

func fetch(ctx context.Context) context.Context { return ctx }

func validate(ctx context.Context, next state.Step) state.Step {
	if !widgetFrom(ctx).valid {
		return state.Exit(ctx, state.NewTerminalStepFunc(invalid))
	}
	return state.Continue(ctx, next)
}

// invalid ends the pass. A controller would end it with queue.Done.
func invalid(context.Context) {
	fmt.Println("done: invalid")
}

func apply(ctx context.Context) context.Context { return ctx }

// When's true branch is every step after the predicate. Here it cleans up,
// removes the finalizer and ends the pass; when the widget is not being
// deleted, the pass carries on to update.
func ExampleWhen() {
	pass := state.Sequence(
		state.When(isDeleting,
			state.Do(cleanup),
			state.NewTerminalStepFunc(removeFinalizer),
		),
		state.Do(update),
	)

	for _, w := range []widget{{name: "deleting", deleting: true}, {name: "live"}} {
		fmt.Println("==", w.name)
		state.Run(withWidget(context.Background(), w), pass)
	}

	// Output:
	// == deleting
	// cleanup
	// removeFinalizer
	// == live
	// update
}

func isDeleting(ctx context.Context) bool { return widgetFrom(ctx).deleting }

func update(ctx context.Context) context.Context {
	fmt.Println("update")
	return ctx
}

func cleanup(ctx context.Context) context.Context {
	fmt.Println("cleanup")
	return ctx
}

func removeFinalizer(context.Context) {
	fmt.Println("removeFinalizer")
}

// ForEach runs one step per item, in order. The items can be a slice or an
// iter.Seq, and are read when the pass runs, not when it is built.
func ExampleForEach() {
	pods := []string{"pod-a", "pod-b", "pod-c"}

	pass := state.Sequence(
		state.ForEach(func(context.Context) []string { return pods }, restart),
		state.ForEach(func(context.Context) iter.Seq[string] { return slices.Values(pods) }, check),
	)
	state.Run(context.Background(), pass)

	// Output:
	// restart pod-a
	// restart pod-b
	// restart pod-c
	// check pod-a
	// check pod-b
	// check pod-c
}

func restart(pod string) state.NewStep {
	return state.Do(func(ctx context.Context) context.Context {
		fmt.Println("restart", pod)
		return ctx
	})
}

func check(pod string) state.NewStep {
	return state.Do(func(ctx context.Context) context.Context {
		fmt.Println("check", pod)
		return ctx
	})
}

// Exit ends the pass from inside a step. The steps given to it run, and
// nothing after the step that returned it does: report is an ordinary step,
// but update never runs.
func ExampleExit() {
	pass := state.Sequence(
		state.NewStepFunc(checkQuota),
		state.Do(update),
	)
	state.Run(withWidget(context.Background(), widget{name: "big", replicas: 5}), pass)

	// Output:
	// checkQuota: 5 replicas
	// report: over quota
}

func checkQuota(ctx context.Context, next state.Step) state.Step {
	replicas := widgetFrom(ctx).replicas
	fmt.Printf("checkQuota: %d replicas\n", replicas)
	if replicas > 3 {
		return state.Exit(ctx, report)
	}
	return state.Continue(ctx, next)
}

var report = state.Do(func(ctx context.Context) context.Context {
	fmt.Println("report: over quota")
	return ctx
})

// widget is the object the examples reconcile.
type widget struct {
	name     string
	valid    bool
	deleting bool
	replicas int
}

type widgetKey struct{}

func withWidget(ctx context.Context, w widget) context.Context {
	return context.WithValue(ctx, widgetKey{}, w)
}

func widgetFrom(ctx context.Context) widget {
	return ctx.Value(widgetKey{}).(widget)
}
