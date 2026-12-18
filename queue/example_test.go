package queue_test

import (
	"context"
	"fmt"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/state"
)

// queue.Done is a step: the pass ends by naming it, and the key is marked
// done exactly once.
func ExampleDone() {
	q := &fake.FakeInterface{}
	ctx := queue.NewQueueOperationsCtx().WithValue(context.Background(), q)

	state.Run(ctx, state.Sequence(
		state.Do(reconcile),
		queue.Done,
		state.Do(reconcile), // never runs: Done ends the pass
	))

	fmt.Println("done calls:", q.DoneCallCount())

	// Output:
	// reconcile
	// done calls: 1
}

func reconcile(ctx context.Context) context.Context {
	fmt.Println("reconcile")
	return ctx
}
