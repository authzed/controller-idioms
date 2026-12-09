package status

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/authzed/controller-idioms/conditions"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// MyObject mirrors the fixture used throughout pause/steps_test.go: a
// minimal object that implements HasStatusConditions via
// conditions.StatusWithConditions. Status must be initialized to a non-nil
// *MyObjectStatus for GetStatusConditions to work (see
// conditions.StatusWithConditions.GetStatusConditions).
type MyObject struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	conditions.StatusWithConditions[*MyObjectStatus] `json:"-"`
}

type MyObjectStatus struct {
	ObservedGeneration          int64 `json:"observedGeneration,omitempty"`
	conditions.StatusConditions `json:"conditions"`
}

func newMyObject() *MyObject {
	return &MyObject{
		Status: &MyObjectStatus{
			Conditions: []metav1.Condition{},
		},
	}
}

// DeepCopyObject implements runtime.Object so MyObject satisfies
// HasStatusConditions, letting Batched's flush copy it before mutating.
func (o *MyObject) DeepCopyObject() runtime.Object {
	c := *o
	c.ObjectMeta = *o.DeepCopy()
	if o.Status != nil {
		statusCopy := *o.Status
		statusCopy.Conditions = append([]metav1.Condition(nil), o.Status.Conditions...)
		c.Status = &statusCopy
	}
	return &c
}

// captureErrors swaps in a test-only utilruntime.ErrorHandlers for the
// duration of the test and returns an accessor for what was reported. Used
// to observe status.Set/Remove's out-of-extent reporting and Batched's
// flush-error reporting, both of which are documented to go through
// utilruntime.HandleError rather than change control flow.
func captureErrors(t *testing.T) func() []error {
	t.Helper()
	orig := utilruntime.ErrorHandlers
	var mu sync.Mutex
	var errs []error
	utilruntime.ErrorHandlers = []utilruntime.ErrorHandler{
		func(_ context.Context, err error, _ string, _ ...any) {
			mu.Lock()
			defer mu.Unlock()
			errs = append(errs, err)
		},
	}
	t.Cleanup(func() { utilruntime.ErrorHandlers = orig })
	return func() []error {
		mu.Lock()
		defer mu.Unlock()
		out := make([]error, len(errs))
		copy(out, errs)
		return out
	}
}

func TestBatchedFlushesOnceWithFinalConditionState(t *testing.T) {
	obj := newMyObject()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	ctx := ctxObject.WithValue(t.Context(), obj)

	var patchCount int
	var patched *MyObject
	patchStatus := func(_ context.Context, o *MyObject) error {
		patchCount++
		patched = o
		return nil
	}

	pipeline := Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Init"})
			return ctx
		}),
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Degraded", Status: metav1.ConditionTrue, Reason: "Missing"})
			Remove(ctx, "Ready")
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.Equal(t, 1, patchCount)
	require.NotNil(t, patched)
	require.Nil(t, patched.FindStatusCondition("Ready"))
	require.NotNil(t, patched.FindStatusCondition("Degraded"))
	require.Equal(t, metav1.ConditionTrue, patched.FindStatusCondition("Degraded").Status)
}

func TestBatchedNoMutationsMeansZeroPatches(t *testing.T) {
	obj := newMyObject()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	ctx := ctxObject.WithValue(t.Context(), obj)

	var patchCount int
	patchStatus := func(_ context.Context, _ *MyObject) error {
		patchCount++
		return nil
	}

	nextRan := false
	pipeline := state.Sequence(
		Batched(ctxObject, patchStatus,
			state.Do(func(ctx context.Context) context.Context { return ctx }),
		),
		state.Do(func(ctx context.Context) context.Context {
			nextRan = true
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.Equal(t, 0, patchCount)
	require.True(t, nextRan)
}

func TestBatchedFlushesOnRequeuedTermination(t *testing.T) {
	obj := newMyObject()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	fakeQueue := &fake.FakeInterface{}
	queueOps := queue.NewQueueOperationsCtx()

	ctx := ctxObject.WithValue(t.Context(), obj)
	ctx = queueOps.WithValue(ctx, fakeQueue)

	var patchCount int
	var patched *MyObject
	patchStatus := func(_ context.Context, o *MyObject) error {
		patchCount++
		patched = o
		return nil
	}

	nextRan := false
	pipeline := Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Reconciling", Status: metav1.ConditionTrue, Reason: "InProgress"})
			return ctx
		}),
		state.NewTerminalStepFunc(func(ctx context.Context) {
			queueOps.Requeue(ctx)
		}),
		state.Do(func(ctx context.Context) context.Context {
			nextRan = true
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.False(t, nextRan, "pipeline terminated via Requeue, next step should not run")
	require.Equal(t, 1, fakeQueue.RequeueCallCount())
	require.Equal(t, 1, patchCount, "flush must still happen on a terminated (requeued) extent")
	require.NotNil(t, patched)
	require.NotNil(t, patched.FindStatusCondition("Reconciling"))
}

func TestBatchedDoesNotFlushOnPanic(t *testing.T) {
	obj := newMyObject()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	ctx := ctxObject.WithValue(t.Context(), obj)

	var patchCount int
	patchStatus := func(_ context.Context, _ *MyObject) error {
		patchCount++
		return nil
	}

	pipeline := Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ShouldNotBePersisted"})
			return ctx
		}),
		state.NewStepFunc(func(_ context.Context, _ state.Step) state.Step {
			panic("deliberate panic for TestBatchedDoesNotFlushOnPanic")
		}),
	)

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		state.Run(ctx, pipeline)
	}()

	require.NotNil(t, recovered, "the panic must propagate, not be swallowed")
	require.Equal(t, 0, patchCount, "flush must not run when the wrapped extent panicked")
	require.Nil(t, obj.FindStatusCondition("Ready"), "the object itself must not be mutated by an unflushed panic path")
}

func TestBatchedFlushErrorReportedNotFatal(t *testing.T) {
	getErrors := captureErrors(t)

	obj := newMyObject()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	ctx := ctxObject.WithValue(t.Context(), obj)

	boom := errors.New("boom")
	var patchCount int
	patchStatus := func(_ context.Context, _ *MyObject) error {
		patchCount++
		return boom
	}

	nextRan := false
	pipeline := state.Sequence(
		Batched(ctxObject, patchStatus,
			state.Do(func(ctx context.Context) context.Context {
				Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Whatever"})
				return ctx
			}),
		),
		state.Do(func(ctx context.Context) context.Context {
			nextRan = true
			return ctx
		}),
	)

	require.NotPanics(t, func() {
		state.Run(ctx, pipeline)
	})

	require.Equal(t, 1, patchCount)
	require.True(t, nextRan, "a flush error must not change the pipeline's outcome")

	errs := getErrors()
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], boom)
}

func TestSetOutsideBatchedIsALoggedNoop(t *testing.T) {
	getErrors := captureErrors(t)

	require.NotPanics(t, func() {
		Set(t.Context(), metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Whatever"})
	})

	errs := getErrors()
	require.Len(t, errs, 1)
	require.Contains(t, errs[0].Error(), "status.Set")
	require.Contains(t, errs[0].Error(), "Ready")
}

func TestRemoveOutsideBatchedIsALoggedNoop(t *testing.T) {
	getErrors := captureErrors(t)

	require.NotPanics(t, func() {
		Remove(t.Context(), "Ready")
	})

	errs := getErrors()
	require.Len(t, errs, 1)
	require.Contains(t, errs[0].Error(), "status.Remove")
	require.Contains(t, errs[0].Error(), "Ready")
}

func TestBatchedOrderingLaterSetOfSameTypeWins(t *testing.T) {
	obj := newMyObject()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	ctx := ctxObject.WithValue(t.Context(), obj)

	var patched *MyObject
	patchStatus := func(_ context.Context, o *MyObject) error {
		patched = o
		return nil
	}

	pipeline := Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "First"})
			return ctx
		}),
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Second"})
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.NotNil(t, patched)
	cond := patched.FindStatusCondition("Ready")
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, "Second", cond.Reason)
	// exactly one Ready condition: the second Set replaced the first rather
	// than appending alongside it.
	count := 0
	for _, c := range *patched.GetStatusConditions() {
		if c.Type == "Ready" {
			count++
		}
	}
	require.Equal(t, 1, count)
}

// TestBatchedDoesNotMutateCachedObject is a regression test mirroring
// pause's: the object placed in ctx stands in for one read from an informer
// cache, and flush must mutate a copy of it, never the object itself.
func TestBatchedDoesNotMutateCachedObject(t *testing.T) {
	obj := newMyObject()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	ctx := ctxObject.WithValue(t.Context(), obj)

	var patched *MyObject
	patchStatus := func(_ context.Context, o *MyObject) error {
		patched = o
		return nil
	}

	pipeline := Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Whatever"})
			return ctx
		}),
	)
	state.Run(ctx, pipeline)

	require.NotNil(t, patched)
	require.NotSame(t, obj, patched, "patchStatus must receive a copy, not the cached object")
	require.Nil(t, obj.FindStatusCondition("Ready"), "the cached object must not be mutated by flush")
	require.NotNil(t, patched.FindStatusCondition("Ready"))
}

// TestBatchedFlushMissingObjectIsLoggedNoop covers a step that calls Set but
// whose object key was never populated in context: flush must not panic,
// must not patch, and must report the problem via utilruntime.HandleError.
func TestBatchedFlushMissingObjectIsLoggedNoop(t *testing.T) {
	getErrors := captureErrors(t)

	// ctxObject is deliberately never given a value: object.MustValue(ctx)
	// would panic on a nil *MyObject default.
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	ctx := t.Context()

	var patchCount int
	patchStatus := func(_ context.Context, _ *MyObject) error {
		patchCount++
		return nil
	}

	pipeline := Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Whatever"})
			return ctx
		}),
	)

	require.NotPanics(t, func() {
		state.Run(ctx, pipeline)
	})

	require.Equal(t, 0, patchCount)
	errs := getErrors()
	require.Len(t, errs, 1)
	require.Contains(t, errs[0].Error(), "Batched flush")
}

// queueFixture returns a context carrying obj under ctxObject and a fake
// queue under the default queue-operations key, plus an event log that the
// fake queue and the returned patchStatus append to in call order.
func queueFixture(t *testing.T, obj *MyObject, patchErr error) (context.Context, *typedctx.DefaultingKey[*MyObject], *fake.FakeInterface, func(context.Context, *MyObject) error, *[]string, **MyObject) {
	t.Helper()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	fakeQueue := &fake.FakeInterface{}
	var events []string
	var patched *MyObject
	fakeQueue.DoneStub = func() { events = append(events, "done") }
	fakeQueue.RequeueStub = func() { events = append(events, "requeue") }
	fakeQueue.RequeueAPIErrStub = func(error) { events = append(events, "requeueAPIErr") }
	fakeQueue.RequeueErrStub = func(error) { events = append(events, "requeueErr") }
	patchStatus := func(_ context.Context, o *MyObject) error {
		events = append(events, "patch")
		patched = o
		return patchErr
	}
	ctx := ctxObject.WithValue(t.Context(), obj)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, fakeQueue)
	return ctx, ctxObject, fakeQueue, patchStatus, &events, &patched
}

func setReady(ctx context.Context) context.Context {
	Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ok"})
	return ctx
}

func TestBatchedHoldsQueueOpUntilFlush(t *testing.T) {
	ctx, ctxObject, fakeQueue, patchStatus, events, patched := queueFixture(t, newMyObject(), nil)

	state.Run(ctx, Batched(ctxObject, patchStatus, state.Do(setReady), queue.Done))

	require.Equal(t, []string{"patch", "done"}, *events)
	require.Equal(t, 1, fakeQueue.DoneCallCount())
	require.NotNil(t, (*patched).FindStatusCondition("Ready"))
}

func TestBatchedFlushErrorRequeues(t *testing.T) {
	boom := errors.New("boom")
	ctx, ctxObject, fakeQueue, patchStatus, events, _ := queueFixture(t, newMyObject(), boom)

	state.Run(ctx, Batched(ctxObject, patchStatus, state.Do(setReady), queue.Done))

	require.Equal(t, []string{"patch", "requeueErr"}, *events)
	require.Equal(t, 1, fakeQueue.RequeueErrCallCount())
	require.ErrorIs(t, fakeQueue.RequeueErrArgsForCall(0), boom)
	require.Equal(t, 0, fakeQueue.DoneCallCount())
}

func TestBatchedFlushAPIErrorRequeuesAPIErr(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "myobjects"}, "o", errors.New("modified"))
	ctx, ctxObject, fakeQueue, patchStatus, events, _ := queueFixture(t, newMyObject(), conflict)

	state.Run(ctx, Batched(ctxObject, patchStatus, state.Do(setReady), queue.Done))

	require.Equal(t, []string{"patch", "requeueAPIErr"}, *events)
	require.Equal(t, conflict, fakeQueue.RequeueAPIErrArgsForCall(0))
}

// A failed status write must never end the pass Done, whatever the step asked
// for: the real RequeueAPIErr policy requeues instead.
func TestBatchedFlushErrorKeepsKeyQueued(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "myobjects"}, "o", errors.New("no"))
	cases := map[string]state.NewStep{
		"requeue after": queue.RequeueAfter(5 * time.Second),
		"done":          queue.Done,
	}
	for name, terminal := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, ctxObject, fakeQueue, patchStatus, _, _ := queueFixture(t, newMyObject(), forbidden)
			var doneCalls int
			var requeues []time.Duration
			ops := queue.NewOperations(
				func() { doneCalls++ },
				func(d time.Duration) { requeues = append(requeues, d) },
				func() {},
			)
			fakeQueue.RequeueAPIErrStub = ops.RequeueAPIErr

			state.Run(ctx, Batched(ctxObject, patchStatus, state.Do(setReady), terminal))

			require.Zero(t, doneCalls)
			require.Equal(t, []time.Duration{0}, requeues)
		})
	}
}

func setDegraded(ctx context.Context) context.Context {
	Set(ctx, metav1.Condition{Type: "Degraded", Status: metav1.ConditionTrue, Reason: "Late"})
	return ctx
}

func TestFlushWritesNowAndEndFlushWritesNothing(t *testing.T) {
	ctx, ctxObject, _, patchStatus, events, patched := queueFixture(t, newMyObject(), nil)

	var during []string
	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(setReady),
		Flush(ctxObject, patchStatus),
		state.Do(func(ctx context.Context) context.Context {
			during = append(during, *events...)
			require.NotNil(t, Pending(ctx, ctxObject).FindStatusCondition("Ready"))
			return ctx
		}),
		queue.Done,
	))

	require.Equal(t, []string{"patch"}, during)
	require.Equal(t, []string{"patch", "done"}, *events)
	require.NotNil(t, (*patched).FindStatusCondition("Ready"))
}

func TestFlushErrorRequeuesAndStops(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"plain error", errors.New("boom"), "requeueErr"},
		{"api error", apierrors.NewConflict(schema.GroupResource{Resource: "myobjects"}, "o", errors.New("modified")), "requeueAPIErr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, ctxObject, _, patchStatus, events, _ := queueFixture(t, newMyObject(), tc.err)

			ran := false
			state.Run(ctx, Batched(ctxObject, patchStatus,
				state.Do(setReady),
				Flush(ctxObject, patchStatus),
				state.Do(func(ctx context.Context) context.Context {
					ran = true
					return ctx
				}),
				queue.Done,
			))

			require.False(t, ran)
			require.Equal(t, []string{"patch", tc.want}, *events)
		})
	}
}

func TestFlushLaterMutationsWrittenAtEnd(t *testing.T) {
	ctx, ctxObject, _, patchStatus, events, patched := queueFixture(t, newMyObject(), nil)

	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(setReady),
		Flush(ctxObject, patchStatus),
		state.Do(setDegraded),
		queue.Done,
	))

	require.Equal(t, []string{"patch", "patch", "done"}, *events)
	require.NotNil(t, (*patched).FindStatusCondition("Ready"), "end write keeps the flushed changes")
	require.NotNil(t, (*patched).FindStatusCondition("Degraded"))
}

func TestWriteAfterFlushDoesNotSendStaleResourceVersion(t *testing.T) {
	obj := newMyObject()
	obj.SetResourceVersion("1")
	ctx, ctxObject, _, _, _, _ := queueFixture(t, obj, nil)

	live := 1
	var patched *MyObject
	patches := 0
	patchStatus := func(_ context.Context, o *MyObject) error {
		if rv := o.GetResourceVersion(); rv != "" && rv != strconv.Itoa(live) {
			return apierrors.NewConflict(schema.GroupResource{Resource: "myobjects"}, "o", errors.New("stale"))
		}
		live++
		patches++
		patched = o
		return nil
	}

	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(setReady),
		Flush(ctxObject, patchStatus),
		state.Do(setDegraded),
		queue.Done,
	))

	require.Equal(t, 2, patches, "the end flush must not conflict with the earlier Flush")
	require.NotNil(t, patched.FindStatusCondition("Ready"))
	require.NotNil(t, patched.FindStatusCondition("Degraded"))
}

func wrote(rv string) state.NewStep {
	return state.Do(func(ctx context.Context) context.Context {
		Wrote(ctx, rv)
		return ctx
	})
}

// A step that writes the object itself moves its resourceVersion; the status
// write that follows must carry the new one, not the entry object's.
func TestWroteMovesThePrecondition(t *testing.T) {
	t.Run("end write", func(t *testing.T) {
		obj := newMyObject()
		obj.SetResourceVersion("1")
		ctx, ctxObject, _, patchStatus, events, patched := queueFixture(t, obj, nil)

		state.Run(ctx, Batched(ctxObject, patchStatus,
			wrote("7"),
			state.Do(setReady),
			queue.Done,
		))

		require.Equal(t, []string{"patch", "done"}, *events)
		require.Equal(t, "7", (*patched).GetResourceVersion())
		require.Equal(t, "1", obj.GetResourceVersion(), "the context object must not be mutated")
	})

	t.Run("after a Flush", func(t *testing.T) {
		obj := newMyObject()
		obj.SetResourceVersion("1")
		ctx, ctxObject, _, patchStatus, events, patched := queueFixture(t, obj, nil)

		state.Run(ctx, Batched(ctxObject, patchStatus,
			state.Do(setReady),
			Flush(ctxObject, patchStatus),
			wrote("9"),
			state.Do(setDegraded),
			queue.Done,
		))

		require.Equal(t, []string{"patch", "patch", "done"}, *events)
		require.Equal(t, "9", (*patched).GetResourceVersion())
	})

	t.Run("used once", func(t *testing.T) {
		obj := newMyObject()
		obj.SetResourceVersion("1")
		ctx, ctxObject, _, _, _, _ := queueFixture(t, obj, nil)
		var rvs []string
		patchStatus := func(_ context.Context, o *MyObject) error {
			rvs = append(rvs, o.GetResourceVersion())
			return nil
		}

		state.Run(ctx, Batched(ctxObject, patchStatus,
			wrote("7"),
			state.Do(setReady),
			Flush(ctxObject, patchStatus),
			state.Do(setDegraded),
			queue.Done,
		))

		require.Equal(t, []string{"7", ""}, rvs, "the Flush moved the resourceVersion past 7")
	})

	t.Run("kept by a write with nothing to change", func(t *testing.T) {
		obj := newMyObject()
		obj.SetResourceVersion("1")
		ctx, ctxObject, _, patchStatus, events, patched := queueFixture(t, obj, nil)

		state.Run(ctx, Batched(ctxObject, patchStatus,
			wrote("7"),
			Flush(ctxObject, patchStatus),
			state.Do(setReady),
			queue.Done,
		))

		require.Equal(t, []string{"patch", "done"}, *events, "the Flush had nothing to write")
		require.Equal(t, "7", (*patched).GetResourceVersion())
	})

	t.Run("kept by a failed write", func(t *testing.T) {
		obj := newMyObject()
		obj.SetResourceVersion("1")
		ctx, ctxObject, _, _, _, _ := queueFixture(t, obj, nil)
		var rvs []string
		failing := func(_ context.Context, o *MyObject) error {
			rvs = append(rvs, o.GetResourceVersion())
			return errors.New("boom")
		}
		patchStatus := func(_ context.Context, o *MyObject) error {
			rvs = append(rvs, o.GetResourceVersion())
			return nil
		}

		state.Run(ctx, Batched(ctxObject, patchStatus,
			wrote("7"),
			state.Do(setReady),
			state.Do(func(ctx context.Context) context.Context {
				b, _ := boxKey.Value(ctx)
				require.ErrorContains(t, write(ctx, b, ctxObject, failing), "boom")
				return ctx
			}),
			state.Do(setDegraded),
			queue.Done,
		))

		require.Equal(t, []string{"7", "7"}, rvs)
	})

	t.Run("Handle", func(t *testing.T) {
		obj := newMyObject()
		obj.SetResourceVersion("1")
		ctx, ctxObject, _, patchStatus, _, patched := queueFixture(t, obj, nil)
		h := Of[*MyObject](ctxObject)

		state.Run(ctx, h.Batched(patchStatus,
			state.Do(func(ctx context.Context) context.Context {
				h.Wrote(ctx, "7")
				h.Set(ctx, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ok"})
				return ctx
			}),
			queue.Done,
		))

		require.Equal(t, "7", (*patched).GetResourceVersion())
	})
}

func TestWroteOutsideBatchedIsALoggedNoop(t *testing.T) {
	errs := captureErrors(t)

	Wrote(t.Context(), "7")
	Of(typedctx.WithDefault[*MyObject](nil)).Wrote(t.Context(), "7")

	require.Len(t, errs(), 2)
}

func TestFlushErrorWithoutQueueIsReportedAndStops(t *testing.T) {
	getErrors := captureErrors(t)
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	ctx := ctxObject.WithValue(t.Context(), newMyObject())
	boom := errors.New("boom")

	ran := false
	require.NotPanics(t, func() {
		state.Run(ctx, Batched(ctxObject,
			func(context.Context, *MyObject) error { return boom },
			state.Do(setReady),
			Flush(ctxObject, func(context.Context, *MyObject) error { return boom }),
			state.Do(func(ctx context.Context) context.Context {
				ran = true
				return ctx
			}),
		))
	})

	require.False(t, ran)
	errs := getErrors()
	require.NotEmpty(t, errs)
	require.ErrorIs(t, errs[0], boom)
}

func TestFlushOutsideBatchedIsALoggedNoop(t *testing.T) {
	errs := captureErrors(t)
	ctx, ctxObject, _, patchStatus, events, _ := queueFixture(t, newMyObject(), nil)

	ran := false
	state.Run(ctx, state.Sequence(Flush(ctxObject, patchStatus), state.Do(func(ctx context.Context) context.Context {
		ran = true
		return ctx
	})))

	require.True(t, ran)
	require.Empty(t, *events)
	require.Len(t, errs(), 1)
}

func TestBatchedNoChangeNoPatch(t *testing.T) {
	obj := newMyObject()
	obj.Status.ObservedGeneration = 3
	ctx, ctxObject, fakeQueue, patchStatus, events, _ := queueFixture(t, obj, nil)

	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			Update(ctx, func(o *MyObject) { o.Status.ObservedGeneration = 3 })
			return ctx
		}),
		queue.Done,
	))

	require.Equal(t, []string{"done"}, *events)
	require.Equal(t, 1, fakeQueue.DoneCallCount())
}

func TestBatchedUpdateWholeObject(t *testing.T) {
	obj := newMyObject()
	obj.Status.ObservedGeneration = 1
	ctx, ctxObject, fakeQueue, patchStatus, events, patched := queueFixture(t, obj, nil)

	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(setReady),
		state.Do(func(ctx context.Context) context.Context {
			Update(ctx, func(o *MyObject) { o.Status.ObservedGeneration = 7 })
			Remove(ctx, "Ready")
			return ctx
		}),
		queue.Done,
	))

	require.Equal(t, []string{"patch", "done"}, *events)
	require.Equal(t, 1, fakeQueue.DoneCallCount())
	require.Equal(t, int64(7), (*patched).Status.ObservedGeneration)
	require.Nil(t, (*patched).FindStatusCondition("Ready"), "mutations apply in call order")
	require.Equal(t, int64(1), obj.Status.ObservedGeneration, "the context object must not be mutated")
}

func TestPendingSeesRecordedMutations(t *testing.T) {
	obj := newMyObject()
	ctx, ctxObject, _, patchStatus, _, patched := queueFixture(t, obj, nil)

	var pending *MyObject
	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(setReady),
		state.Do(func(ctx context.Context) context.Context {
			Update(ctx, func(o *MyObject) { o.Status.ObservedGeneration = 9 })
			pending = Pending(ctx, ctxObject)
			require.Same(t, obj, ctxObject.MustValue(ctx), "steps still read the pre-flush object")
			return ctx
		}),
		queue.Done,
	))

	require.NotNil(t, pending)
	require.NotSame(t, obj, pending)
	require.NotNil(t, pending.FindStatusCondition("Ready"))
	require.Equal(t, int64(9), pending.Status.ObservedGeneration)
	require.Nil(t, obj.FindStatusCondition("Ready"))
	require.Equal(t, int64(9), (*patched).Status.ObservedGeneration, "Pending must not drain the recorded mutations")
}

func TestBatchedPanicDoesNotReplayQueueOp(t *testing.T) {
	ctx, ctxObject, fakeQueue, patchStatus, events, _ := queueFixture(t, newMyObject(), nil)
	queueOps := queue.NewQueueOperationsCtx()

	pipeline := Batched(ctxObject, patchStatus,
		state.Do(setReady),
		state.NewStepFunc(func(ctx context.Context, _ state.Step) state.Step {
			queueOps.Done(ctx)
			panic("deliberate panic after a queue op")
		}),
	)

	require.Panics(t, func() { state.Run(ctx, pipeline) })
	require.Empty(t, *events)
	require.Equal(t, 0, fakeQueue.DoneCallCount())
}

func TestBatchedContinueFlushErrorReported(t *testing.T) {
	getErrors := captureErrors(t)
	boom := errors.New("boom")
	ctx, ctxObject, _, patchStatus, events, _ := queueFixture(t, newMyObject(), boom)

	nextRan := false
	state.Run(ctx, state.Sequence(
		Batched(ctxObject, patchStatus, state.Do(setReady)),
		state.Do(func(ctx context.Context) context.Context {
			nextRan = true
			return ctx
		}),
	))

	require.True(t, nextRan)
	require.Equal(t, []string{"patch"}, *events, "a continuing extent issues no queue operation")
	errs := getErrors()
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], boom)
}

func TestBatchedHeldQueueOpCancelsExtent(t *testing.T) {
	ctx, ctxObject, fakeQueue, patchStatus, _, _ := queueFixture(t, newMyObject(), nil)
	queueOps := queue.NewQueueOperationsCtx()

	var stepCtxErr error
	var patchCtxErr error
	nextRan := false
	state.Run(ctx, Batched(ctxObject,
		func(ctx context.Context, o *MyObject) error {
			patchCtxErr = ctx.Err()
			return patchStatus(ctx, o)
		},
		state.Do(setReady),
		state.Do(func(ctx context.Context) context.Context {
			queueOps.Done(ctx)
			stepCtxErr = ctx.Err()
			return ctx
		}),
		state.Do(func(ctx context.Context) context.Context {
			nextRan = true
			return ctx
		}),
	))

	require.Error(t, stepCtxErr, "a recorded queue op stops the extent, as the real queue's would")
	require.NoError(t, patchCtxErr, "the flush must not run under the extent's cancelled context")
	require.False(t, nextRan)
	require.Equal(t, 1, fakeQueue.DoneCallCount())
}

func TestBatchedQueueOpsRecordTermination(t *testing.T) {
	ctx, ctxObject, _, patchStatus, _, _ := queueFixture(t, newMyObject(), nil)

	var inner, outer state.Outcome
	observe := func(dst *state.Outcome) state.Middleware {
		return state.AfterOutcome(func(ctx context.Context, o state.Outcome) context.Context {
			*dst = o
			return ctx
		})
	}
	state.Run(ctx, observe(&outer).Wrap(Batched(ctxObject, patchStatus,
		state.Do(setReady),
		observe(&inner).Wrap(queue.Done),
	)))

	require.Equal(t, state.OutcomeTerminated, inner.Kind)
	require.Equal(t, "done", inner.Detail)
	require.Equal(t, state.OutcomeTerminated, outer.Kind)
	require.Equal(t, "done", outer.Detail)
}

func TestBatchedFlushErrorRecordsRequeuedTermination(t *testing.T) {
	boom := errors.New("boom")
	ctx, ctxObject, _, patchStatus, _, _ := queueFixture(t, newMyObject(), boom)

	var outer state.Outcome
	state.Run(ctx, state.AfterOutcome(func(ctx context.Context, o state.Outcome) context.Context {
		outer = o
		return ctx
	}).Wrap(Batched(ctxObject, patchStatus, state.Do(setReady), queue.Done)))

	require.Equal(t, state.OutcomeTerminated, outer.Kind)
	require.Equal(t, "requeued", outer.Detail)
	require.ErrorIs(t, outer.Cause, boom)
}

// TestBatchedObjectSetInsideTerminatedExtent pins a documented limitation: a
// terminated extent's after hook sees only the context Batched was entered
// with, so an object key filled inside the extent is invisible to the flush.
func TestBatchedObjectSetInsideTerminatedExtent(t *testing.T) {
	getErrors := captureErrors(t)
	obj := newMyObject()
	ctxObject := typedctx.WithDefault[*MyObject](nil)
	fakeQueue := &fake.FakeInterface{}
	var events []string
	fakeQueue.DoneStub = func() { events = append(events, "done") }
	var patched *MyObject
	patchStatus := func(_ context.Context, o *MyObject) error {
		events = append(events, "patch")
		patched = o
		return nil
	}
	ctx := queue.NewQueueOperationsCtx().WithValue(t.Context(), fakeQueue)

	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(func(ctx context.Context) context.Context {
			return ctxObject.WithValue(ctx, obj)
		}),
		state.Do(setReady),
		queue.Done,
	))

	require.Equal(t, []string{"done"}, events, "no patch, and the held Done is still replayed once")
	require.Nil(t, patched)
	errs := getErrors()
	require.Len(t, errs, 1)
	require.Contains(t, errs[0].Error(), "object not found")
}

func TestBatchedParallelQueueOpsFirstWins(t *testing.T) {
	ctx, ctxObject, fakeQueue, patchStatus, _, _ := queueFixture(t, newMyObject(), nil)
	var mu sync.Mutex
	fakeQueue.DoneStub = nil
	fakeQueue.RequeueStub = nil
	queueOps := queue.NewQueueOperationsCtx()

	branch := func(op func(context.Context)) state.NewStep {
		return state.NewTerminalStepFunc(func(ctx context.Context) {
			mu.Lock()
			defer mu.Unlock()
			op(ctx)
		})
	}
	state.Run(ctx, Batched(ctxObject, patchStatus,
		state.Do(setReady),
		state.Parallel(branch(queueOps.Done), branch(queueOps.Requeue)),
	))

	require.Equal(t, 1, fakeQueue.DoneCallCount()+fakeQueue.RequeueCallCount(),
		"exactly one real queue op however many branches terminate")
}

func TestUpdateOutsideBatchedIsALoggedNoop(t *testing.T) {
	getErrors := captureErrors(t)

	require.NotPanics(t, func() {
		Update(t.Context(), func(*MyObject) {})
	})

	errs := getErrors()
	require.Len(t, errs, 1)
	require.Contains(t, errs[0].Error(), "status.Update")
}
