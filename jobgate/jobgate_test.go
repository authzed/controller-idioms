package jobgate

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	applybatchv1 "k8s.io/client-go/applyconfigurations/batch/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	clientgotesting "k8s.io/client-go/testing"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/idiomtest"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

const (
	testNS      = "ns"
	hashKey     = "example.com/gate-hash"
	targetHash  = "target"
	managedKey  = "example.com/managed"
	pollPeriod  = 7 * time.Second
	jobResource = "jobs"
)

var (
	jobsGVR = batchv1.SchemeGroupVersion.WithResource("jobs")
	podsGVR = corev1.SchemeGroupVersion.WithResource("pods")

	testOwner = types.NamespacedName{Namespace: testNS, Name: "owner"}
	testConv  = resource.Conventions{
		FieldManager:          "test-controller",
		ManagedLabel:          managedKey,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	ctxOwner = ctxkey.New[types.NamespacedName]()
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, batchv1.AddToScheme(s))
	return s
}

func newJob(name, gateHash string, cond batchv1.JobConditionType) *batchv1.Job {
	ann := map[string]string{testConv.OwnerAnnotationKey(testOwner): "owned"}
	if gateHash != "" {
		ann[hashKey] = gateHash
	}
	j := &batchv1.Job{
		TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNS, Name: name,
			Labels:      map[string]string{managedKey: "true"},
			Annotations: ann,
		},
	}
	if cond != "" {
		j.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue}}
	}
	return j
}

func newPod(name, jobName string) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNS, Name: name,
			Labels:      map[string]string{managedKey: "true", "job-name": jobName},
			Annotations: map[string]string{testConv.OwnerAnnotationKey(testOwner): "owned"},
		},
	}
}

// fixedHash is a target hash that does not come from the context.
type fixedHash string

func (h fixedHash) MustValue(context.Context) string { return string(h) }

var ctxCurrent = ctxkey.New[*batchv1.Job]()

type harness struct {
	f     *idiomtest.Fixture
	gate  *Gate
	build func(context.Context) (*applybatchv1.JobApplyConfiguration, error)
	// done is what the gate's done func reports.
	done bool
	// records makes the guarded step record the target hash, so done
	// reports true from then on.
	records  bool
	nextRan  bool
	initLen  int
	order    []string
	nextJob  *batchv1.Job
	nextSeen bool
}

func newHarness(t *testing.T, objs ...runtime.Object) *harness {
	t.Helper()
	f := idiomtest.New(t, idiomtest.WithScheme(testScheme(t)), idiomtest.WithObjects(objs...))
	jobs := f.NewResource[*batchv1.Job, *applybatchv1.JobApplyConfiguration](testConv, jobsGVR,
		func(nn types.NamespacedName) *applybatchv1.JobApplyConfiguration {
			return applybatchv1.Job(nn.Name, nn.Namespace)
		})
	pods := f.NewResource[*corev1.Pod, *applycorev1.PodApplyConfiguration](testConv, podsGVR,
		func(nn types.NamespacedName) *applycorev1.PodApplyConfiguration {
			return applycorev1.Pod(nn.Name, nn.Namespace)
		})
	h := &harness{f: f}
	h.build = func(context.Context) (*applybatchv1.JobApplyConfiguration, error) {
		return applybatchv1.Job("job-"+targetHash, testNS).
			WithLabels(map[string]string{managedKey: "true"}).
			WithAnnotations(map[string]string{testConv.OwnerAnnotationKey(testOwner): "owned"}), nil
	}
	managed := component.NewManaged(jobs, ctxOwner, hashKey,
		func(ctx context.Context) (*applybatchv1.JobApplyConfiguration, error) { return h.build(ctx) }).
		WithCurrent(ctxCurrent)
	h.gate = New(managed, pods, fixedHash(targetHash), func(context.Context) bool { return h.done }).WithPoll(pollPeriod)
	h.initLen = len(f.Actions())
	return h
}

func (h *harness) record(name string) state.NewStep {
	return state.Do(func(ctx context.Context) context.Context {
		h.order = append(h.order, name)
		return ctx
	})
}

// runGate runs the gate around one step that records it ran.
func (h *harness) runGate() idiomtest.Result {
	next := state.Do(func(ctx context.Context) context.Context {
		h.nextRan = true
		h.order = append(h.order, "next")
		h.nextJob, h.nextSeen = ctxCurrent.Value(ctx)
		if h.records {
			h.done = true
		}
		return ctx
	})
	return h.f.Run(state.Do(func(ctx context.Context) context.Context {
		return ctxOwner.Set(ctx, testOwner)
	}), h.gate.Around(next))
}

// runCleanup reaches the cleanup with done reporting true.
func (h *harness) runCleanup() idiomtest.Result {
	h.done = true
	return h.runGate()
}

// waitForJobCache waits until the gate's Job cache lists what the server
// has, as the watch would before the next pass.
func (h *harness) waitForJobCache(t *testing.T) {
	t.Helper()
	ctx := ctxOwner.Set(t.Context(), testOwner)
	require.Eventually(t, func() bool {
		live, err := h.f.Client().Resource(jobsGVR).Namespace(testNS).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		cached, err := h.gate.jobs.List(ctx)
		return err == nil && len(cached) == len(live.Items)
	}, 5*time.Second, time.Millisecond)
}

// deletes returns the names deleted since the harness was built, by resource.
func (h *harness) deletes(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, a := range h.writes() {
		d, ok := a.(clientgotesting.DeleteAction)
		require.True(t, ok, "only deletes expected, got %s", a.GetVerb())
		out[d.GetResource().Resource] = append(out[d.GetResource().Resource], d.GetName())
	}
	return out
}

// writes returns the apply/delete actions recorded since the harness was built.
func (h *harness) writes() []clientgotesting.Action {
	var out []clientgotesting.Action
	for _, a := range h.f.Actions()[h.initLen:] {
		switch a.GetVerb() {
		case "patch", "delete", "create", "update":
			out = append(out, a)
		}
	}
	return out
}

func TestNewPanicsOnNilArgument(t *testing.T) {
	h := newHarness(t)
	jobs, pods, target := h.gate.jobs, h.gate.pods, fixedHash(targetHash)
	done := func(context.Context) bool { return false }

	require.PanicsWithValue(t, "jobgate.New: nil jobs", func() { New(nil, pods, target, done) })
	require.PanicsWithValue(t, "jobgate.New: nil pods", func() { New(jobs, nil, target, done) })
	require.PanicsWithValue(t, "jobgate.New: nil hash", func() { New(jobs, pods, nil, done) })
	require.PanicsWithValue(t, "jobgate.New: nil done", func() { New(jobs, pods, target, nil) })
}

func TestGateDoneRunsStepsWithoutJob(t *testing.T) {
	h := newHarness(t)
	h.done = true
	h.runGate().RequireContinued(t)
	require.True(t, h.nextRan)
	require.Empty(t, h.writes())
}

// A Job left running for a hash the target moved away from is deleted once
// the guarded steps run, even when done let them run without a Job, so a
// config reverted while its Job runs does not leave that Job running for
// good.
func TestAroundDeletesRunningJobForAnotherHash(t *testing.T) {
	h := newHarness(t, newJob("stale", "other", ""))
	h.done = true
	h.runGate()
	require.True(t, h.nextRan)
	require.Equal(t, map[string][]string{jobResource: {"stale"}}, h.deletes(t))
}

func TestGateBuildAPIErrorRequeuesAPIErr(t *testing.T) {
	h := newHarness(t)
	h.build = func(context.Context) (*applybatchv1.JobApplyConfiguration, error) {
		return nil, apierrors.NewForbidden(jobsGVR.GroupResource(), "job", errors.New("no"))
	}
	h.runGate()
	require.Equal(t, 1, h.f.Queue().RequeueAPIErrCallCount())
	require.Equal(t, 0, h.f.Queue().RequeueErrCallCount())
	require.Empty(t, h.writes())
}

func TestGateRun(t *testing.T) {
	h := newHarness(t, newJob("old-a", "other", ""), newJob("old-b", "", batchv1.JobComplete))
	onRunRan := false
	h.gate.OnRun(func(next state.Step) state.Step {
		return state.StepFunc(func(ctx context.Context) state.Step {
			onRunRan = true
			require.Empty(t, h.writes(), "OnRun must run before the apply")
			return state.Continue(ctx, next)
		})
	})
	h.runGate()

	require.True(t, onRunRan)
	require.False(t, h.nextRan)
	q := h.f.Queue()
	require.Equal(t, 1, q.RequeueAfterCallCount())
	require.Equal(t, pollPeriod, q.RequeueAfterArgsForCall(0))
	require.Equal(t, 0, q.RequeueCallCount()+q.RequeueErrCallCount()+q.RequeueAPIErrCallCount()+q.DoneCallCount())

	w := h.writes()
	require.Len(t, w, 3)
	apply, ok := w[0].(clientgotesting.PatchAction)
	require.True(t, ok)
	require.Equal(t, types.ApplyPatchType, apply.GetPatchType())
	require.Equal(t, "job-"+targetHash, apply.GetName())
	require.Contains(t, string(apply.GetPatch()), `"`+hashKey+`":"`+targetHash+`"`)

	deleted := make([]string, 0, len(w)-1)
	for _, a := range w[1:] {
		d, ok := a.(clientgotesting.DeleteAction)
		require.True(t, ok, "extras are deleted after the apply")
		require.NotNil(t, d.GetDeleteOptions().PropagationPolicy, "an old Job's pods must not be orphaned")
		require.Equal(t, metav1.DeletePropagationBackground, *d.GetDeleteOptions().PropagationPolicy)
		deleted = append(deleted, d.GetName())
	}
	require.ElementsMatch(t, []string{"old-a", "old-b"}, deleted)

	_, err := h.f.Client().Resource(jobsGVR).Namespace(testNS).Get(context.Background(), "job-"+targetHash, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestGateRunOnRunTerminates(t *testing.T) {
	h := newHarness(t)
	h.gate.OnRun(queue.Requeue)
	h.runGate()
	require.Equal(t, 1, h.f.Queue().RequeueCallCount())
	require.Equal(t, 0, h.f.Queue().RequeueAfterCallCount())
	require.Empty(t, h.writes())
	require.False(t, h.nextRan)
}

func TestGateWaitPending(t *testing.T) {
	h := newHarness(t, newJob("current", targetHash, ""), newJob("old", "other", ""))
	h.runGate()
	q := h.f.Queue()
	require.Equal(t, 1, q.RequeueAfterCallCount())
	require.Equal(t, pollPeriod, q.RequeueAfterArgsForCall(0))
	require.False(t, h.nextRan)
	require.Empty(t, h.writes())
}

func TestGateFailed(t *testing.T) {
	h := newHarness(t, newJob("current", targetHash, batchv1.JobFailed))
	var failedJob *batchv1.Job
	h.gate.OnFailed(state.NewTerminalStepFunc(func(ctx context.Context) {
		failedJob, _ = ctxCurrent.Value(ctx)
		queue.NewQueueOperationsCtx().Done(ctx)
	}))
	h.gate.OnComplete(h.record("complete"))
	h.runGate().RequireDone(t)
	require.NotNil(t, failedJob)
	require.Equal(t, "current", failedJob.Name)
	require.False(t, h.nextRan)
	require.Empty(t, h.order)
	require.Empty(t, h.writes())
}

func TestGateComplete(t *testing.T) {
	h := newHarness(t, newJob("current", targetHash, batchv1.JobComplete))
	h.gate.OnComplete(h.record("complete"))
	h.runGate().RequireContinued(t)
	require.Equal(t, []string{"complete", "next"}, h.order)
	require.True(t, h.nextSeen)
	require.Equal(t, "current", h.nextJob.Name)
	require.Empty(t, h.writes(), "the completed Job is kept until done reports true")
}

// done reads a cache, which can see the cleanup's delete of the completed
// Job before it sees the record the guarded steps wrote. Here done stays
// false across two passes, as such a lagging cache would report. Deleting
// the Job on the first pass let the second find no Job and done false, so
// it applied the Job again.
func TestGateKeepsTargetJobWhileDoneLags(t *testing.T) {
	h := newHarness(t, newJob("current", targetHash, batchv1.JobComplete))

	h.runGate().RequireContinued(t)
	h.waitForJobCache(t)
	h.runGate().RequireContinued(t)

	require.Equal(t, []string{"next", "next"}, h.order)
	require.Empty(t, h.writes(), "no delete, and no second apply")
}

// The pass where the guarded steps record the target hash keeps the Job,
// since done read false as it began. The first pass where done reports true
// deletes it, and the pass after runs the steps with no Job and no writes.
func TestGateDeletesTargetJobOnFirstPassDoneIsTrue(t *testing.T) {
	h := newHarness(t, newJob("current", targetHash, batchv1.JobComplete))
	h.records = true

	h.runGate().RequireContinued(t)
	require.Empty(t, h.writes())

	h.runGate().RequireContinued(t)
	require.Equal(t, map[string][]string{jobResource: {"current"}}, h.deletes(t))
	h.waitForJobCache(t)

	h.runGate().RequireContinued(t)
	require.Equal(t, []string{"next", "next", "next"}, h.order)
	require.Len(t, h.writes(), 1, "only the second pass's delete")
}

// done never holds up the steps after Around: on the pass that records,
// done read false as it began, so the cleanup keeps the Job, and the pass
// still runs on.
func TestStepAfterAroundRunsOnTheRecordingPass(t *testing.T) {
	h := newHarness(t, newJob("current", targetHash, batchv1.JobComplete))
	recordStep := state.Do(func(ctx context.Context) context.Context {
		h.order = append(h.order, "record")
		h.done = true
		return ctx
	})
	h.f.Run(state.Do(func(ctx context.Context) context.Context {
		return ctxOwner.Set(ctx, testOwner)
	}), h.gate.Around(recordStep), h.record("after")).RequireContinued(t)
	require.Equal(t, []string{"record", "after"}, h.order)
	require.Empty(t, h.writes(), "the Job is kept until a pass begins with done true")
}

// A NotFound from deleting a Job or a pod means it is already gone: the
// cache the gate lists from can lag the API server.
func TestDeleteNotFoundIsGone(t *testing.T) {
	notFound := func(gvr schema.GroupVersionResource) clientgotesting.ReactionFunc {
		return func(a clientgotesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(gvr.GroupResource(), a.(clientgotesting.DeleteAction).GetName())
		}
	}

	t.Run("run deletes a Job", func(t *testing.T) {
		h := newHarness(t, newJob("old", "other", ""))
		h.f.Client().(clientgotesting.FakeClient).PrependReactor("delete", "jobs", notFound(jobsGVR))
		h.runGate()
		q := h.f.Queue()
		require.Equal(t, 1, q.RequeueAfterCallCount())
		require.Equal(t, pollPeriod, q.RequeueAfterArgsForCall(0))
		require.Zero(t, q.RequeueAPIErrCallCount()+q.RequeueErrCallCount()+q.RequeueCallCount())
		require.Len(t, h.writes(), 2, "the apply, then the delete")
	})
	t.Run("cleanup deletes a Job", func(t *testing.T) {
		h := newHarness(t, newJob("old", "other", ""))
		h.f.Client().(clientgotesting.FakeClient).PrependReactor("delete", "jobs", notFound(jobsGVR))
		h.runCleanup().RequireContinued(t)
		require.Equal(t, map[string][]string{jobResource: {"old"}}, h.deletes(t))
	})
	t.Run("cleanup deletes a pod", func(t *testing.T) {
		h := newHarness(t, newPod("orphan", "gone"), newPod("orphan-2", "gone"))
		h.f.Client().(clientgotesting.FakeClient).PrependReactor("delete", "pods", notFound(podsGVR))
		h.runCleanup().RequireContinued(t)
		require.ElementsMatch(t, []string{"orphan", "orphan-2"}, h.deletes(t)["pods"])
	})
}

func TestCleanupDeletesEveryJob(t *testing.T) {
	h := newHarness(t,
		newJob("done", targetHash, batchv1.JobComplete),
		newJob("running", targetHash, ""),
		newJob("other", "other", batchv1.JobComplete),
		newJob("stale", "other", ""),
		newJob("failed", "other", batchv1.JobFailed),
	)
	h.runCleanup().RequireContinued(t)
	require.True(t, h.nextRan)

	for _, a := range h.writes() {
		d, ok := a.(clientgotesting.DeleteAction)
		require.True(t, ok)
		require.NotNil(t, d.GetDeleteOptions().PropagationPolicy)
		require.Equal(t, metav1.DeletePropagationBackground, *d.GetDeleteOptions().PropagationPolicy)
	}
	require.ElementsMatch(t, []string{"done", "running", "other", "stale", "failed"}, h.deletes(t)[jobResource])
}

// The cleanup leaves the pods of the Jobs it just deleted, the target Job
// included once done reports true, to the garbage collector, and continues.
// It deletes the pods of a Job that no longer exists.
func TestCleanupLeavesDeletedJobPodsToTheGC(t *testing.T) {
	h := newHarness(t,
		newJob("stale", "other", ""),
		newPod("live", "stale"),
		newJob("done", targetHash, batchv1.JobComplete),
		newPod("done-pod", "done"),
		newPod("orphan", "gone"),
	)
	h.runCleanup().RequireContinued(t)
	require.True(t, h.nextRan, "the guarded steps run before the cleanup")
	deletes := h.deletes(t)
	require.ElementsMatch(t, []string{"stale", "done"}, deletes[jobResource])
	require.Equal(t, []string{"orphan"}, deletes["pods"])
}

// Until done reports true, the cleanup keeps the target Job and leaves its
// pods alone, rather than taking them for pods of a Job that is gone. Jobs
// for other hashes still go, and the cleanup continues.
func TestCleanupKeepsTargetJobAndPodsUntilDone(t *testing.T) {
	h := newHarness(t,
		newJob("done", targetHash, batchv1.JobComplete),
		newPod("done-pod", "done"),
		newJob("stale", "other", ""),
	)
	h.runGate().RequireContinued(t)
	require.True(t, h.nextRan)
	require.Equal(t, map[string][]string{jobResource: {"stale"}}, h.deletes(t))
}

func TestCleanupDeletesOrphanPods(t *testing.T) {
	unlabelled := newPod("no-job-name", "")
	delete(unlabelled.Labels, "job-name")
	h := newHarness(t, newPod("orphan", "gone"), unlabelled)
	h.runCleanup().RequireContinued(t)
	require.True(t, h.nextRan)

	w := h.writes()
	require.Len(t, w, 1)
	d, ok := w[0].(clientgotesting.DeleteAction)
	require.True(t, ok)
	require.Equal(t, "pods", d.GetResource().Resource)
	require.Equal(t, "orphan", d.GetName())
	require.Nil(t, d.GetDeleteOptions().PropagationPolicy)
}

// Steps that end the pass leave the cleanup for a later pass.
func TestCleanupWaitsForTheGuardedSteps(t *testing.T) {
	h := newHarness(t, newJob("done", targetHash, batchv1.JobComplete))
	h.f.Run(state.Do(func(ctx context.Context) context.Context {
		return ctxOwner.Set(ctx, testOwner)
	}), h.gate.Around(queue.RequeueAfter(time.Second)))
	require.Equal(t, 1, h.f.Queue().RequeueAfterCallCount())
	require.Empty(t, h.writes())
}
