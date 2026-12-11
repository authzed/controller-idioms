package jobgate

import (
	"context"
	"errors"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	applybatchv1 "k8s.io/client-go/applyconfigurations/batch/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"

	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/hash"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// jobNameLabel is the label the Job controller sets on the pods it creates.
const jobNameLabel = "job-name"

// doneKey holds what done reported when the gate ran, for the cleanup.
type doneKey struct{}

// Gate runs a Job for a target hash and holds the steps it guards until that
// Job completes. Build one with New, and set optional behaviour with its
// methods. Each method changes the Gate in place and returns it, as
// Kubernetes apply configurations do. Set every option before calling
// Around. The steps Around returns read the Gate on every pass, so changing
// it once they run is not safe.
type Gate struct {
	jobs       *component.Managed[*batchv1.Job, *applybatchv1.JobApplyConfiguration]
	pods       *resource.Resource[*corev1.Pod, *applycorev1.PodApplyConfiguration]
	hash       typedctx.MustValueContext[string]
	done       func(context.Context) bool
	onRun      state.NewStep
	onComplete state.NewStep
	onFailed   state.NewStep
	poll       time.Duration
}

// New returns a Gate. It panics if any argument is nil.
//
// jobs finds, builds and applies the gate's Jobs. The gate uses its
// Resource, OwnerKey, Selector, HashKey, Build and CurrentKey:
//
//   - HashKey is the annotation carrying the hash a Job was run for; the
//     gate sets it on the built Job, so Build need not.
//   - Build returns the Job to run for the target hash, which it reads
//     from the context like any other value.
//   - CurrentKey, when set (component.Managed.WithCurrent), receives the Job
//     that carries the target hash, for the hooks and the guarded steps.
//
// The gate ignores the Managed's other settings: WithHasher (the gate
// compares the target hash itself), OnApplied, OnMultipleMatches,
// OnApplyError and WithDeleteOptions. Do not also run jobs.Ensure or Discard
// in a pass the gate runs in: Ensure writes its own hash under HashKey, so it
// and the gate would keep replacing each other's Jobs, and Discard would
// delete a Job the gate is waiting on. jobs.Teardown is fine on the owner's
// deletion path; it uses WithDeleteOptions, so set background propagation
// there or the Jobs' pods are orphaned.
//
// pods is the Jobs' pods. They are found with jobs' OwnerKey and Selector,
// so the Job's pod template must carry what they match.
//
// hash reads the target hash from the context.
//
// done reports whether the object the Job gates already reflects the target
// hash: for example, whether the Deployment a migration gates carries the
// target hash in an annotation. When it reports true, the guarded steps run
// with no Job. That covers both the work already being done and recorded,
// and a target that needs no Job at all. The gated object, not the Job, is
// the record that the work ran, so the guarded steps must record the target
// hash there (in the example, by applying the Deployment with that
// annotation) for done to report true on later passes. done only decides
// whether to skip the Job; it never holds up the guarded steps or the steps
// after them. The gate deletes the completed Job on the first pass where
// done reports true, which is usually the pass the record's own watch event
// starts. Steps that never record leave the completed Job in place.
func New(
	jobs *component.Managed[*batchv1.Job, *applybatchv1.JobApplyConfiguration],
	pods *resource.Resource[*corev1.Pod, *applycorev1.PodApplyConfiguration],
	hash typedctx.MustValueContext[string],
	done func(context.Context) bool,
) *Gate {
	switch {
	case jobs == nil:
		panic("jobgate.New: nil jobs")
	case pods == nil:
		panic("jobgate.New: nil pods")
	case hash == nil:
		panic("jobgate.New: nil hash")
	case done == nil:
		panic("jobgate.New: nil done")
	}
	return &Gate{jobs: jobs, pods: pods, hash: hash, done: done}
}

// OnRun sets a step that runs before the Job is applied. It must continue for
// the apply to happen.
func (g *Gate) OnRun(hook state.NewStep) *Gate {
	g.onRun = hook
	return g
}

// OnComplete sets a step that runs before the guarded steps when the current
// Job completed.
func (g *Gate) OnComplete(hook state.NewStep) *Gate {
	g.onComplete = hook
	return g
}

// OnFailed sets a step that runs when the current Job failed; it must end
// the pass. Without one, the pass ends with Done.
func (g *Gate) OnFailed(hook state.NewStep) *Gate {
	g.onFailed = hook
	return g
}

// WithPoll sets the requeue delay while a Job runs. Without one, the pass
// requeues rate-limited (queue.Requeue), so the re-checks back off, and the
// Job's watch events start the pass that sees it finish.
func (g *Gate) WithPoll(poll time.Duration) *Gate {
	g.poll = poll
	return g
}

// Around guards steps with the gate, then cleans up after them.
//
// The gate lists the Jobs and finds the one carrying the target hash. If
// New's done func reports true, or that Job completed (after OnComplete),
// steps run. If no Job carries the hash, OnRun runs, the built Job is
// applied, Jobs for any other hash are deleted, and the pass requeues after
// the poll delay (WithPoll). A failed Job runs OnFailed. Otherwise the Job
// is still running and the pass requeues after the poll delay.
//
// steps must record the target hash on the object the Job gates, so that
// done reports true on later passes.
//
// If steps continue, the cleanup deletes the Jobs for other hashes with
// background propagation, so the garbage collector removes their pods, and
// deletes any pods left from Jobs that no longer exist. It deletes the Job
// for the target hash only when done reported true as the pass began: done
// reads a cache, which may see the Job's deletion before it sees the record
// the steps just wrote, and a pass that saw neither would run the Job again.
// Until then the cleanup keeps that Job and its pods, and the next pass that
// reads the record deletes the Job. The cleanup then continues: it ends the
// pass only when it cannot list the Jobs or pods or a delete fails. A
// NotFound from any delete means the object is already gone and is not an
// error.
func (g *Gate) Around(steps ...state.NewStep) state.NewStep {
	return g.gate(state.Sequence(append(slices.Clone(steps), g.cleanup())...))
}

// named makes step a state named for verb and the Jobs' resource.
func (g *Gate) named(verb string, step state.NewStep) state.NewStep {
	return state.Named(verb+" "+g.jobs.Resource().GVR().Resource, step)
}

func jobCondition(j *batchv1.Job, t batchv1.JobConditionType) bool {
	for _, c := range j.Status.Conditions {
		if c.Type == t {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func objectKey(o metav1.Object) types.NamespacedName {
	return types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}
}

// forHash reports whether j was run for h.
func (g *Gate) forHash(j *batchv1.Job, h string) bool {
	return j.Annotations != nil && hash.SecureEqual(j.Annotations[g.jobs.HashKey()], h)
}

// apiStatusError is an error carrying a Kubernetes API status.
type apiStatusError interface {
	error
	apierrors.APIStatus
}

// requeueErr uses RequeueAPIErr for API status errors, RequeueErr otherwise.
func requeueErr(ctx context.Context, ops queue.OperationsContext, err error) {
	if _, ok := errors.AsType[apiStatusError](err); ok {
		ops.RequeueAPIErr(ctx, err)
	} else {
		ops.RequeueErr(ctx, err)
	}
}

// gate runs next once the target Job completed, or done reports true; see
// Around.
func (g *Gate) gate(next state.NewStep) state.NewStep {
	return g.named("Gate", state.NewStepFunc(func(ctx context.Context, after state.Step) state.Step {
		ops := queue.NewQueueOperationsCtx()

		jobs, err := g.jobs.List(ctx)
		if err != nil {
			ops.RequeueErr(ctx, err)
			return nil
		}

		target := g.hash.MustValue(ctx)
		var current *batchv1.Job
		for _, j := range jobs {
			if g.forHash(j, target) {
				current = j
				break
			}
		}
		if current != nil && g.jobs.CurrentKey() != nil {
			ctx = g.jobs.CurrentKey().Set(ctx, current)
		}

		// The cleanup reads this reading rather than calling done again, so
		// a record the steps write in this pass never lets it delete the
		// target Job: only a later pass that reads the record does.
		recorded := g.done(ctx)
		ctx = context.WithValue(ctx, doneKey{}, recorded)

		switch {
		case recorded:
			return state.Continue(ctx, next(after))
		case current == nil:
			return hookThen(ctx, g.onRun, g.run(jobs, target))
		case jobCondition(current, batchv1.JobFailed):
			if g.onFailed == nil {
				ops.Done(ctx)
				return nil
			}
			return state.Continue(ctx, g.onFailed(after))
		case jobCondition(current, batchv1.JobComplete):
			return hookThen(ctx, g.onComplete, next(after))
		default:
			ops.RequeueAfter(ctx, g.poll)
			return nil
		}
	}))
}

// hookThen continues through hook (when set) in front of next.
func hookThen(ctx context.Context, hook state.NewStep, next state.Step) state.Step {
	if hook == nil {
		return state.Continue(ctx, next)
	}
	return state.Continue(ctx, hook(next))
}

// run applies the Job for target, deletes the others, and requeues after the
// poll delay.
func (g *Gate) run(jobs []*batchv1.Job, target string) state.Step {
	return state.StepFunc(func(ctx context.Context) state.Step {
		ops := queue.NewQueueOperationsCtx()

		job, err := g.jobs.Build(ctx)
		if err != nil {
			requeueErr(ctx, ops, err)
			return nil
		}
		job = job.WithAnnotations(map[string]string{g.jobs.HashKey(): target})
		if job.GetName() == nil || job.GetNamespace() == nil {
			ops.RequeueErr(ctx, errors.New("jobgate: built job has no name or namespace"))
			return nil
		}
		nn := types.NamespacedName{Namespace: *job.GetNamespace(), Name: *job.GetName()}
		res := g.jobs.Resource()
		if _, err := res.Apply(ctx, nn, job, res.Conventions().FieldManager, true); err != nil {
			ops.RequeueAPIErr(ctx, err)
			return nil
		}

		for _, j := range jobs {
			if g.forHash(j, target) {
				continue
			}
			// Background propagation deletes the old Job's pods with it; the
			// API server's default for Jobs would orphan them.
			if err := res.Delete(ctx, objectKey(j), resource.WithPropagation(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
				ops.RequeueAPIErr(ctx, err)
				return nil
			}
		}

		ops.RequeueAfter(ctx, g.poll)
		return nil
	})
}

// listPods returns the pods the owner index ties to the Jobs' owner and that
// match the Jobs' selector, skipping pods with no labels, as
// component.Managed.List does for the Jobs.
func (g *Gate) listPods(ctx context.Context) ([]*corev1.Pod, error) {
	owner := g.jobs.OwnerKey().MustValue(ctx)
	pods, err := g.pods.ByOwnerIndex(owner.String())
	if err != nil {
		return nil, err
	}
	selector := g.jobs.Selector(ctx)
	out := make([]*corev1.Pod, 0, len(pods))
	for _, p := range pods {
		if p.Labels != nil && selector.Matches(labels.Set(p.Labels)) {
			out = append(out, p)
		}
	}
	return out, nil
}

// cleanup deletes the Jobs the guarded steps no longer need and the pods of
// Jobs that are gone. It keeps the target Job until the gate saw done
// report true; see Around.
func (g *Gate) cleanup() state.NewStep {
	return g.named("Clean up", state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		ops := queue.NewQueueOperationsCtx()

		jobs, err := g.jobs.List(ctx)
		if err != nil {
			ops.RequeueErr(ctx, err)
			return nil
		}
		jobPods, err := g.listPods(ctx)
		if err != nil {
			ops.RequeueErr(ctx, err)
			return nil
		}

		target := g.hash.MustValue(ctx)
		recorded, _ := ctx.Value(doneKey{}).(bool)
		kept := make(map[string]struct{}, 1)
		deleted := make(map[string]struct{}, len(jobs))
		for _, j := range jobs {
			if !recorded && g.forHash(j, target) {
				kept[j.Name] = struct{}{}
				continue
			}
			deleted[j.Name] = struct{}{}
			if err := g.jobs.Resource().Delete(ctx, objectKey(j), resource.WithPropagation(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
				ops.RequeueAPIErr(ctx, err)
				return nil
			}
		}

		for _, p := range jobPods {
			jobName, ok := p.Labels[jobNameLabel]
			if !ok {
				continue
			}
			if _, ok := kept[jobName]; ok {
				continue
			}
			// The garbage collector removes the pods of a Job just deleted
			// with background propagation.
			if _, ok := deleted[jobName]; ok {
				continue
			}
			if err := g.pods.Delete(ctx, objectKey(p)); err != nil && !apierrors.IsNotFound(err) {
				ops.RequeueAPIErr(ctx, err)
				return nil
			}
		}

		return state.Continue(ctx, next)
	}))
}
