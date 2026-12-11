package idiomtest

import (
	"context"
	"sync"
	"testing"

	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/viz"
)

// Result reports how one Run or RunFor call ended.
type Result struct {
	// Outcomes lists, in dispatch order, how each step passed to that Run
	// or RunFor call ended: continued, terminated, cancelled, or panicked.
	Outcomes []state.Outcome

	fixture *Fixture
	// queue is the queue calls made during this Run or RunFor call alone.
	queue queueTotals
}

// Run dispatches steps against f.Context() via state.AmbientDispatch,
// running them to completion, and returns a Result describing how the
// pipeline ended. The Result's Require* checks count only the queue calls
// this call made. The counts on f.Queue() itself accumulate across every
// Run/RunFor call made on f -- see the Fixture doc comment.
func (f *Fixture) Run(steps ...state.NewStep) Result {
	f.t.Helper()
	return f.run("", steps)
}

// RunFor is Run, additionally tagging the context with instance (see
// viz.WithInstance) so f's recorder tracks this run's current state under
// that instance ID.
func (f *Fixture) RunFor(instance string, steps ...state.NewStep) Result {
	f.t.Helper()
	return f.run(instance, steps)
}

func (f *Fixture) run(instance string, steps []state.NewStep) Result {
	// outcomes is guarded by mu because state.Parallel dispatches its
	// branches concurrently, and each branch's steps run through this same
	// AfterOutcome closure -- see status/status.go's box accumulator for the
	// same pattern.
	var mu sync.Mutex
	var outcomes []state.Outcome
	ctx := state.WithAmbientMiddleware(f.ctx, state.AfterOutcome(func(ctx context.Context, o state.Outcome) context.Context {
		mu.Lock()
		defer mu.Unlock()
		outcomes = append(outcomes, o)
		return ctx
	}))
	if instance != "" {
		ctx = viz.WithInstance(ctx, instance)
	}

	before := f.queueTotals()
	state.Run(ctx, state.AmbientDispatch(steps...))
	mu.Lock()
	defer mu.Unlock()
	return Result{Outcomes: outcomes, fixture: f, queue: f.queueTotals().minus(before)}
}

// Trace renders f's recorder as a Mermaid stateDiagram-v2 covering every
// step observed across every Run/RunFor call made on f so far, not only the
// call r came from. Empty if nothing has run yet.
func (r Result) Trace() string {
	return r.fixture.trace()
}

func (f *Fixture) trace() string {
	s, err := f.recorder.Mermaid(pipelineName)
	if err != nil {
		return ""
	}
	return s
}

// queueTotals is a point-in-time snapshot of f.Queue()'s accumulated call
// counts, one field per queue.Interface method.
type queueTotals struct {
	done, requeue, requeueAfter, requeueErr, requeueAPIErr int
}

func (f *Fixture) queueTotals() queueTotals {
	q := f.queue
	return queueTotals{
		done:          q.DoneCallCount(),
		requeue:       q.RequeueCallCount(),
		requeueAfter:  q.RequeueAfterCallCount(),
		requeueErr:    q.RequeueErrCallCount(),
		requeueAPIErr: q.RequeueAPIErrCallCount(),
	}
}

// minus returns the calls made between before and qt.
func (qt queueTotals) minus(before queueTotals) queueTotals {
	return queueTotals{
		done:          qt.done - before.done,
		requeue:       qt.requeue - before.requeue,
		requeueAfter:  qt.requeueAfter - before.requeueAfter,
		requeueErr:    qt.requeueErr - before.requeueErr,
		requeueAPIErr: qt.requeueAPIErr - before.requeueAPIErr,
	}
}

// requeues sums every requeue variant, excluding Done.
func (qt queueTotals) requeues() int {
	return qt.requeue + qt.requeueAfter + qt.requeueErr + qt.requeueAPIErr
}

// total sums every terminal queue operation, Done included.
func (qt queueTotals) total() int {
	return qt.done + qt.requeues()
}

// RequireDone fails t unless the Run that returned r made exactly one Done
// call and no requeue of any kind, logging r.Trace() first.
func (r Result) RequireDone(t testing.TB) {
	t.Helper()
	qt := r.queue
	if qt.done != 1 || qt.requeues() != 0 {
		t.Log(r.Trace())
		t.Fatalf("idiomtest: want exactly one Done call and no requeues; got Done=%d Requeue=%d RequeueAfter=%d RequeueErr=%d RequeueAPIErr=%d",
			qt.done, qt.requeue, qt.requeueAfter, qt.requeueErr, qt.requeueAPIErr)
	}
}

// RequireRequeued fails t unless the Run that returned r made at least one
// requeue call, of any variant, logging r.Trace() first.
func (r Result) RequireRequeued(t testing.TB) {
	t.Helper()
	qt := r.queue
	if qt.requeues() == 0 {
		t.Log(r.Trace())
		t.Fatal("idiomtest: want at least one requeue call, got none")
	}
}

// RequireContinued fails t unless the pipeline ran off the end without any
// terminal queue operation -- no Done and no requeue of any kind made by the
// Run that returned r -- logging r.Trace() first.
func (r Result) RequireContinued(t testing.TB) {
	t.Helper()
	qt := r.queue
	if qt.total() != 0 {
		t.Log(r.Trace())
		t.Fatalf("idiomtest: want the pipeline to run off the end with no terminal queue op; got Done=%d Requeue=%d RequeueAfter=%d RequeueErr=%d RequeueAPIErr=%d",
			qt.done, qt.requeue, qt.requeueAfter, qt.requeueErr, qt.requeueAPIErr)
	}
}
