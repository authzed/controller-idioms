package pause_test

import (
	"context"
	"fmt"
	"time"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/pause"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
)

const pausedLabel = "example.authzed.com/paused"

var widgetKey = ctxkey.New[*widget.Widget]()

// Putting the paused label on a Widget stops the pass at Pause. Pause
// records a Paused condition, so the Widget says why nothing is happening,
// and ends the pass. The steps after it never run. Take the label off and
// Pause removes the condition and lets the pass continue.
func Example() {
	pass := state.Sequence(
		pause.Pause(pausedLabel, widgetKey, patchStatus),
		state.Do(reconcile),
		queue.Done,
	)

	w := widget.New("nightly")
	w.Labels = map[string]string{pausedLabel: ""}
	run(w, pass)

	// Output:
	// write: Paused=True
	// queue: done
}

func reconcile(ctx context.Context) context.Context {
	fmt.Println("reconciling")
	return ctx
}

// A Widget whose spec no retry can fix is paused by the controller itself,
// rather than retried forever. SelfPause writes the Paused condition, then
// labels the Widget, attributed to the controller's UID. A person lifts it
// by removing the label.
func ExampleSelfPause() {
	pass := state.Sequence(
		pause.Pause(pausedLabel, widgetKey, patchStatus),
		state.When(invalidSpec,
			pause.SelfPause(pausedLabel, "controller-uid", widgetKey, patchLabels, patchStatus),
		),
		state.Do(reconcile),
		queue.Done,
	)

	w := widget.New("nightly")
	w.Spec.Replicas = -1
	run(w, pass)

	// Output:
	// write: Paused=True
	// patch: example.authzed.com/paused=controller-uid
	// queue: done
}

func invalidSpec(ctx context.Context) bool {
	return widgetKey.MustValue(ctx).Spec.Replicas < 0
}

func patchStatus(_ context.Context, w *widget.Widget) error {
	if c := w.FindStatusCondition(pause.ConditionTypePaused); c != nil {
		fmt.Printf("write: %s=%s\n", c.Type, c.Status)
	}
	return nil
}

func patchLabels(_ context.Context, w *widget.Widget) error {
	fmt.Printf("patch: %s=%s\n", pausedLabel, w.Labels[pausedLabel])
	return nil
}

// run runs the pass on w with a queue that prints what the pass tells it.
func run(w *widget.Widget, pass state.NewStep) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	q := queue.NewOperations(
		func() { fmt.Println("queue: done") },
		func(after time.Duration) {
			if after == 0 {
				fmt.Println("queue: requeue (rate-limited)")
				return
			}
			fmt.Println("queue: requeue after", after)
		},
		cancel,
	)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, q)

	state.Run(widgetKey.Set(ctx, w), pass)
	if err := q.Error(); err != nil {
		fmt.Println("queue error:", err)
	}
}
