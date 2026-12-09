package events_test

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"github.com/authzed/controller-idioms/events"
	"github.com/authzed/controller-idioms/state"
)

// Recording an event is one line in the pass. The recorder and the object
// are set once, with WithRecorder, and every event step after that reports
// about the object without being handed either.
//
// validate ends the pass with a Warning when the schedule is bad. A real
// controller would follow the warning with queue.Done. Otherwise the pass
// goes on to a Normal event.
func Example() {
	for _, spec := range []string{"*/5 * * * *", "every tuesday"} {
		pass := state.Sequence(
			state.NewStepFunc(validate(spec)),
			events.Normal("Scheduled", "scheduled %q", spec),
		)

		recorder := record.NewFakeRecorder(10)
		state.Run(events.WithRecorder(context.Background(), recorder, job()), pass)
		fmt.Println(drain(recorder))
	}

	// Output:
	// [Normal Scheduled scheduled "*/5 * * * *"]
	// [Warning InvalidSchedule bad cron "every tuesday"]
}

func validate(spec string) func(context.Context, state.Step) state.Step {
	return func(ctx context.Context, next state.Step) state.Step {
		if len(strings.Fields(spec)) != 5 {
			return state.Exit(ctx, events.Warning("InvalidSchedule", "bad cron %q", spec))
		}
		return state.Continue(ctx, next)
	}
}

// Warningf and Normalf record an event from inside a step that goes on
// working, where a separate step would split the logic in two.
func ExampleWarningf() {
	recorder := record.NewFakeRecorder(10)
	ctx := events.WithRecorder(context.Background(), recorder, job())

	state.Run(ctx, state.Do(scale))
	fmt.Println(drain(recorder))

	// Output:
	// [Warning Capped asked for 8, capped at 3 Normal Scaled scaled to 3 replicas]
}

func scale(ctx context.Context) context.Context {
	const maxReplicas = 3
	want := 8
	if want > maxReplicas {
		events.Warningf(ctx, "Capped", "asked for %d, capped at %d", want, maxReplicas)
		want = maxReplicas
	}
	events.Normalf(ctx, "Scaled", "scaled to %d replicas", want)
	return ctx
}

// On records events about another object. The pass reconciles a CronJob,
// and tells the Secret it reads that it was picked up.
func ExampleOn() {
	recorder := record.NewFakeRecorder(10)
	cronJob := job()
	ctx := events.WithRecorder(context.Background(), recorder, cronJob)

	events.Normalf(ctx, "Reconciled", "reconciling")

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials"}}
	events.Normalf(events.On(ctx, secret), "InUse", "used by %s", cronJob.Name)

	fmt.Println(drain(recorder))

	// Output:
	// [Normal Reconciled reconciling Normal InUse used by nightly]
}

// job stands in for the object a controller reconciles. A ConfigMap keeps
// the examples free of a CRD.
func job() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "nightly"}}
}

// drain returns the events the fake recorder holds, in order.
func drain(recorder *record.FakeRecorder) []string {
	recorded := []string{}
	for {
		select {
		case e := <-recorder.Events:
			recorded = append(recorded, e)
		default:
			return recorded
		}
	}
}
