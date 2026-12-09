package status_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/status"
)

// widgetKey holds the Widget a pass reconciles, and widgetStatus is its
// status. Both are made once, at package level.
var (
	widgetKey    = ctxkey.New[*widget.Widget]()
	widgetStatus = status.Of(widgetKey)
)

// Each step records the condition it owns, and nothing is written until the
// pass ends. Then Batched writes the status once, with both conditions, and
// only after that hands queue.Done to the queue.
func Example() {
	pass := widgetStatus.Batched(patch,
		state.Do(setReady),
		state.Do(setProgressing),
		queue.Done,
	)

	run(widget.New("nightly"), pass)

	// Output:
	// write: Ready=True Progressing=False
	// queue: done
}

func setReady(ctx context.Context) context.Context {
	widgetStatus.Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available"})
	return ctx
}

func setProgressing(ctx context.Context) context.Context {
	widgetStatus.Set(ctx, metav1.Condition{Type: "Progressing", Status: metav1.ConditionFalse, Reason: "RolloutComplete"})
	return ctx
}

// When the write fails, the pass has to run again, or the status it
// computed is lost. Batched drops the queue.Done it was holding and requeues
// with the write's error instead.
func ExampleBatched_failedWrite() {
	conflict := func(_ context.Context, w *widget.Widget) error {
		return apierrors.NewConflict(widget.GVR.GroupResource(), w.Name, errors.New("the object has been modified"))
	}

	pass := status.Batched(widgetKey, conflict,
		state.Do(markReady),
		queue.Done,
	)

	run(widget.New("nightly"), pass)

	// Output:
	// queue: requeue (rate-limited)
	// queue error: Operation cannot be fulfilled on widgets.example.authzed.com "nightly": the object has been modified
}

func markReady(ctx context.Context) context.Context {
	status.Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available"})
	status.Remove(ctx, "Degraded")
	return ctx
}

// Update records a change to any status field, not only a condition, and
// the compiler checks the function against the Widget.
func ExampleHandle_Update() {
	w := widget.New("nightly")
	w.Generation = 3
	w.Status.Conditions = []metav1.Condition{{Type: "Degraded", Status: metav1.ConditionTrue, Reason: "ImagePullBackOff"}}

	pass := widgetStatus.Batched(patch,
		state.Do(observe),
		queue.Done,
	)

	run(w, pass)

	// Output:
	// write: observedGeneration=3
	// queue: done
}

// observe records that this pass acted on the Widget's current spec, so an
// old failure no longer applies.
func observe(ctx context.Context) context.Context {
	widgetStatus.Update(ctx, func(w *widget.Widget) { w.Status.ObservedGeneration = w.Generation })
	widgetStatus.Remove(ctx, "Degraded")
	return ctx
}

// Pending is the Widget as the write will make it, for a step that decides
// from status recorded earlier in the pass. Reading it writes nothing; the
// Widget in the context stays as the pass found it.
func ExampleHandle_Pending() {
	w := widget.New("nightly")
	w.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available"}}

	pass := widgetStatus.Batched(patch,
		state.Do(scaleUp),
		state.Do(report),
		queue.Done,
	)

	run(w, pass)

	// Output:
	// pending: Ready=False
	// in context: Ready=True
	// write: Ready=False
	// queue: done
}

func scaleUp(ctx context.Context) context.Context {
	widgetStatus.Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "ScalingUp"})
	return ctx
}

func report(ctx context.Context) context.Context {
	fmt.Println("pending:", conditions(widgetStatus.Pending(ctx)))
	fmt.Println("in context:", conditions(widgetKey.MustValue(ctx)))
	return ctx
}

// Flush writes what was recorded so far, mid-pass, for a step that must not
// run until the status is stored: here, users watch Progressing while the
// Widget scales down. The write at the end then carries the whole status
// again, with what was recorded after the Flush applied on top.
func ExampleFlush() {
	pass := status.Batched(widgetKey, patch,
		state.Do(startScaleDown),
		status.Flush(widgetKey, patch),
		state.Do(scaleDown),
		queue.Done,
	)

	run(widget.New("nightly"), pass)

	// Output:
	// write: Progressing=True
	// scaling down
	// write: Progressing=False Ready=True
	// queue: done
}

func startScaleDown(ctx context.Context) context.Context {
	status.Set(ctx, metav1.Condition{Type: "Progressing", Status: metav1.ConditionTrue, Reason: "ScalingDown"})
	return ctx
}

func scaleDown(ctx context.Context) context.Context {
	fmt.Println("scaling down")
	status.Set(ctx, metav1.Condition{Type: "Progressing", Status: metav1.ConditionFalse, Reason: "ScaledDown"})
	status.Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available"})
	return ctx
}

// A step that writes the Widget itself, here to label it, moves its
// resourceVersion, so a status write that sends the one the pass started
// with would conflict. Wrote hands the status write the resourceVersion the
// label write returned.
func ExampleWrote() {
	w := widget.New("nightly")
	w.ResourceVersion = "6"

	pass := status.Batched(widgetKey, patch,
		state.Do(labelTier),
		state.Do(markReady),
		queue.Done,
	)

	run(w, pass)

	// Output:
	// label: tier=gold
	// write: resourceVersion=7 Ready=True
	// queue: done
}

func labelTier(ctx context.Context) context.Context {
	resourceVersion := applyLabel(widgetKey.MustValue(ctx), "tier", "gold")
	status.Wrote(ctx, resourceVersion)
	return ctx
}

// applyLabel stands in for the client's Apply of a label. It returns the
// resourceVersion the write produced.
func applyLabel(_ *widget.Widget, key, value string) string {
	fmt.Printf("label: %s=%s\n", key, value)
	return "7"
}

// Update and Pending also come as functions, for a pass with no Handle. The
// function passed to Update is checked against the Batched object when the
// status is written, not by the compiler, so a Handle is the better choice.
func ExampleUpdate() {
	w := widget.New("nightly")
	w.Generation = 2

	pass := status.Batched(widgetKey, patch,
		state.Do(func(ctx context.Context) context.Context {
			status.Update(ctx, func(w *widget.Widget) { w.Status.ObservedGeneration = w.Generation })
			fmt.Println("pending:", status.Pending(ctx, widgetKey).Status.ObservedGeneration)
			return ctx
		}),
		queue.Done,
	)

	run(w, pass)

	// Output:
	// pending: 2
	// write: observedGeneration=2
	// queue: done
}

// patch stands in for the client's UpdateStatus. It prints each write, with
// the resourceVersion it is conditional on, if any.
func patch(_ context.Context, w *widget.Widget) error {
	write := []string{}
	if w.ResourceVersion != "" {
		write = append(write, "resourceVersion="+w.ResourceVersion)
	}
	if w.Status.ObservedGeneration != 0 {
		write = append(write, fmt.Sprintf("observedGeneration=%d", w.Status.ObservedGeneration))
	}
	if c := conditions(w); c != "" {
		write = append(write, c)
	}
	fmt.Println("write:", strings.Join(write, " "))
	return nil
}

// conditions lists w's conditions as Type=Status, in order.
func conditions(w *widget.Widget) string {
	out := make([]string, 0, len(w.Status.Conditions))
	for _, c := range w.Status.Conditions {
		out = append(out, c.Type+"="+string(c.Status))
	}
	return strings.Join(out, " ")
}

// run runs pass for w with a queue that prints what it is told, the way a
// controller runs a pass for each key it pulls from its queue.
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
