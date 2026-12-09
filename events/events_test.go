package events

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
)

func drain(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func TestStepsEmitOnTheObjectAndContinue(t *testing.T) {
	rec := record.NewFakeRecorder(10)
	ctx := WithRecorder(context.Background(), rec, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm"}})

	var ran bool
	state.Run(ctx, state.Sequence(
		Normal("Started", "started %s", "now"),
		Warning("Slow", "took %d s", 5),
		state.Do(func(ctx context.Context) context.Context { ran = true; return ctx }),
	))

	require.True(t, ran, "an event step continues")
	require.Equal(t, []string{"Normal Started started now", "Warning Slow took 5 s"}, drain(rec))
}

func TestStepBeforeAnExitInline(t *testing.T) {
	rec := record.NewFakeRecorder(10)
	q := &doneQueue{}
	ctx := queue.NewQueueOperationsCtx().WithValue(WithRecorder(context.Background(), rec, &corev1.ConfigMap{}), q)

	state.Sequence(Warning("Bad", "bad input"), queue.Done).Step().Run(ctx)

	require.True(t, q.done)
	require.Equal(t, []string{"Warning Bad bad input"}, drain(rec))
}

func TestEmitAndOn(t *testing.T) {
	rec := record.NewFakeRecorder(10)
	ctx := WithRecorder(context.Background(), rec, &corev1.ConfigMap{})

	Normalf(ctx, "Created", "created %s", "job-1")
	Warningf(On(ctx, &corev1.Secret{}), "Adopted", "adopted")

	require.Equal(t, []string{"Normal Created created job-1", "Warning Adopted adopted"}, drain(rec))
}

func TestStepIsNamedForItsReason(t *testing.T) {
	var names []string
	mw := state.Before(state.WithStepNameCapture)
	after := state.After(func(ctx context.Context) context.Context {
		names = append(names, state.CapturedStepName(ctx))
		return ctx
	})
	ctx := state.WithAmbientMiddleware(WithRecorder(context.Background(), record.NewFakeRecorder(1), &corev1.ConfigMap{}), state.Compose(mw, after))

	state.Run(ctx, Warning("UnknownTimeZone", "x"))

	require.Equal(t, []string{"UnknownTimeZone"}, names)
}

func TestNoRecorderPanics(t *testing.T) {
	require.Panics(t, func() { Normalf(context.Background(), "R", "m") })
}

type doneQueue struct{ done bool }

func (q *doneQueue) Done()                        { q.done = true }
func (q *doneQueue) Requeue()                     {}
func (q *doneQueue) RequeueAfter(_ time.Duration) {}
func (q *doneQueue) RequeueErr(_ error)           {}
func (q *doneQueue) RequeueAPIErr(_ error)        {}
func (q *doneQueue) Error() error                 { return nil }
