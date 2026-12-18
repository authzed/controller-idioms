package jobgate_test

import (
	"context"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	applyappsv1 "k8s.io/client-go/applyconfigurations/apps/v1"
	applybatchv1 "k8s.io/client-go/applyconfigurations/batch/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/jobgate"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// conv is how the widget controller marks the objects it manages.
var conv = resource.Conventions{
	FieldManager:          "widget-controller",
	ManagedLabel:          "example.authzed.com/managed",
	OwnerAnnotationPrefix: "example.authzed.com/owned-by-",
}

var (
	// widgetKey holds the Widget a pass is for.
	widgetKey = ctxkey.New[types.NamespacedName]()
	// schemaVersion holds the schema version the Widget's data must be
	// migrated to. It is the gate's target hash.
	schemaVersion = ctxkey.New[string]()
)

// versionKey annotates the migration Job with the schema version it migrates
// to, and the Widget's Deployment with the version it was rolled out at.
const versionKey = "example.authzed.com/schema-version"

// A Widget's data must be migrated to a new schema before the Widget rolls
// out. The gate holds the rollout step until a migration Job for the target
// schema version completes. The rollout records the version on the
// Deployment, and migrated reads it back: the Deployment, not the Job, is
// the record that the migration ran.
//
// Pass 1 finds no Job for v2, so it applies one and requeues to check back.
// Once the Job completes, pass 2 rolls out, recording v2. migrated read the
// cache before the record existed, so the gate keeps the Job.
// Pass 3 sees v2 recorded, so it rolls out and deletes the Job.
func Example() {
	cluster := newCluster()
	defer cluster.Close()

	rollOut := state.Do(func(ctx context.Context) context.Context {
		web, version := widgetKey.MustValue(ctx), schemaVersion.MustValue(ctx)
		fmt.Println("rolling out", version)
		deployment := applyappsv1.Deployment(web.Name, web.Namespace).
			WithAnnotations(map[string]string{versionKey: version})
		if _, err := cluster.deployments.Apply(ctx, web, deployment, conv.FieldManager, true); err != nil {
			panic(err) // a real step requeues
		}
		return ctx
	})
	migrated := func(ctx context.Context) bool {
		d, ok := cluster.deployments.GetFromCache(widgetKey.MustValue(ctx))
		return ok && d.Annotations[versionKey] == schemaVersion.MustValue(ctx)
	}

	jobs := component.NewManaged(cluster.jobs, widgetKey, versionKey,
		func(ctx context.Context) (*applybatchv1.JobApplyConfiguration, error) {
			web, version := widgetKey.MustValue(ctx), schemaVersion.MustValue(ctx)
			marks := cluster.jobs.Conventions()
			owner := map[string]string{marks.OwnerAnnotationKey(web): "owned"}
			return applybatchv1.Job(web.Name+"-migrate-"+version, web.Namespace).
				WithLabels(marks.ManagedLabels()).
				WithAnnotations(owner).
				WithSpec(migrateSpec(marks.ManagedLabels(), owner, version)), nil
		})
	migration := jobgate.New(jobs, cluster.pods, schemaVersion, migrated).WithPoll(10 * time.Second)

	web := ownerOf(widget.New("web"))
	fmt.Println("pass 1:")
	cluster.runPass(web, "v2", migration.Around(rollOut))
	fmt.Println("jobs:", cluster.jobNames())

	// The Job controller marks the Job complete; the fake has none, so finish does it.
	cluster.finish("web-migrate-v2", batchv1.JobComplete)
	fmt.Println("pass 2:")
	cluster.runPass(web, "v2", migration.Around(rollOut))
	fmt.Println("jobs:", cluster.jobNames())
	fmt.Println("pass 3:")
	cluster.runPass(web, "v2", migration.Around(rollOut))
	fmt.Println("jobs:", cluster.jobNames())

	// Output:
	// pass 1:
	// queue: requeue after 10s
	// jobs: [web-migrate-v2]
	// pass 2:
	// rolling out v2
	// jobs: [web-migrate-v2]
	// pass 3:
	// rolling out v2
	// jobs: []
}

// When the migration Job fails, the gate runs OnFailed instead of the
// rollout. Here OnFailed reports the Job, which the gate put in the key set
// with WithCurrent (the Jobs' CurrentKey), and ends the pass. The failed Job
// stays on the cluster for someone to inspect. Nothing has recorded the
// migration, so done reports false.
func ExampleGate_failed() {
	cluster := newCluster()
	defer cluster.Close()

	failedJob := ctxkey.New[*batchv1.Job]()
	notMigrated := func(context.Context) bool { return false }
	migration := jobgate.New(migrationJobs(cluster).WithCurrent(failedJob), cluster.pods, schemaVersion, notMigrated).
		WithPoll(10 * time.Second).
		OnFailed(state.NewTerminalStepFunc(func(ctx context.Context) {
			fmt.Println("migration failed:", failedJob.MustValue(ctx).Name)
			queue.NewQueueOperationsCtx().Done(ctx)
		}))
	rollOut := state.Do(func(ctx context.Context) context.Context {
		fmt.Println("rolling out", schemaVersion.MustValue(ctx))
		return ctx
	})

	web := ownerOf(widget.New("web"))
	cluster.runPass(web, "v2", migration.Around(rollOut))
	// The Job controller marks the Job failed; the fake has none, so finish does it.
	cluster.finish("web-migrate-v2", batchv1.JobFailed)
	cluster.runPass(web, "v2", migration.Around(rollOut))
	fmt.Println("jobs:", cluster.jobNames())

	// Output:
	// queue: requeue after 10s
	// migration failed: web-migrate-v2
	// queue: done
	// jobs: [web-migrate-v2]
}

// migrationJobs is the Gate's Jobs from Example.
func migrationJobs(c *cluster) *component.Managed[*batchv1.Job, *applybatchv1.JobApplyConfiguration] {
	return component.NewManaged(c.jobs, widgetKey, versionKey,
		func(ctx context.Context) (*applybatchv1.JobApplyConfiguration, error) {
			web, version := widgetKey.MustValue(ctx), schemaVersion.MustValue(ctx)
			marks := c.jobs.Conventions()
			owner := map[string]string{marks.OwnerAnnotationKey(web): "owned"}
			return applybatchv1.Job(web.Name+"-migrate-"+version, web.Namespace).
				WithLabels(marks.ManagedLabels()).
				WithAnnotations(owner).
				WithSpec(migrateSpec(marks.ManagedLabels(), owner, version)), nil
		})
}

// migrateSpec runs the migration for version once. Its pods carry the same
// managed label and owner annotation as the Job, so the gate finds them to
// clean up.
func migrateSpec(lbls, owner map[string]string, version string) *applybatchv1.JobSpecApplyConfiguration {
	return applybatchv1.JobSpec().WithTemplate(applycorev1.PodTemplateSpec().
		WithLabels(lbls).
		WithAnnotations(owner).
		WithSpec(applycorev1.PodSpec().
			WithRestartPolicy(corev1.RestartPolicyNever).
			WithContainers(applycorev1.Container().
				WithName("migrate").
				WithImage("example.authzed.com/widget-migrate:" + version))))
}

var (
	jobsGVR        = batchv1.SchemeGroupVersion.WithResource("jobs")
	podsGVR        = corev1.SchemeGroupVersion.WithResource("pods")
	deploymentsGVR = appsv1.SchemeGroupVersion.WithResource("deployments")
)

// cluster is a fake API server with Job, Pod and Deployment Resources over
// caches that have conv's owner index installed, as a controller would build
// them. It runs no Job controller: finish plays its part.
type cluster struct {
	client      dynamic.Interface
	closers     []func()
	synced      []func() bool
	jobs        *resource.Resource[*batchv1.Job, *applybatchv1.JobApplyConfiguration]
	pods        *resource.Resource[*corev1.Pod, *applycorev1.PodApplyConfiguration]
	deployments *resource.Resource[*appsv1.Deployment, *applyappsv1.DeploymentApplyConfiguration]
}

func newCluster(objs ...runtime.Object) *cluster {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, batchv1.AddToScheme, appsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			panic(err)
		}
	}
	c := &cluster{client: fake.NewClient(scheme, fake.WithObjects(objs...), fake.WithAPIServerSemantics())}
	c.deployments = watch[*appsv1.Deployment](c, deploymentsGVR, func(nn types.NamespacedName) *applyappsv1.DeploymentApplyConfiguration {
		return applyappsv1.Deployment(nn.Name, nn.Namespace)
	})
	c.jobs = watch[*batchv1.Job](c, jobsGVR, func(nn types.NamespacedName) *applybatchv1.JobApplyConfiguration {
		return applybatchv1.Job(nn.Name, nn.Namespace)
	})
	c.pods = watch[*corev1.Pod](c, podsGVR, func(nn types.NamespacedName) *applycorev1.PodApplyConfiguration {
		return applycorev1.Pod(nn.Name, nn.Namespace)
	})
	return c
}

// watch builds a Resource for gvr over a cache with the owner index. pass
// waits for the cache to sync before it runs a step.
func watch[K informers.Object, A resource.Adoptable[A]](c *cluster, gvr schema.GroupVersionResource, newPatch func(types.NamespacedName) A) *resource.Resource[K, A] {
	ownerIndex := resource.New[K](conv, nil, c.client, gvr, newPatch).OwnerIndex()
	cache := informers.NewSet().Watch[K](informers.NewCluster(c.client), gvr, informers.WithIndex(ownerIndex))
	c.closers = append(c.closers, cache.Close)
	c.synced = append(c.synced, func() bool {
		return cache.Informer().HasSynced() && cached(c, gvr, cache.List(labels.Everything()))
	})
	return resource.New(conv, cache, c.client, gvr, newPatch)
}

func (c *cluster) Close() {
	for _, closeCache := range c.closers {
		closeCache()
	}
}

// runPass is this example's test helper: it runs one pass against
// client/fake for owner with the given target schema version, and prints what
// the pass asked of the queue. It first lets the caches sync and catch up
// with the server, as the watches would before the next pass.
func (c *cluster) runPass(owner types.NamespacedName, version string, step state.NewStep) {
	err := wait.PollUntilContextTimeout(context.Background(), time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return !slices.ContainsFunc(c.synced, func(synced func() bool) bool { return !synced() }), nil
	})
	if err != nil {
		panic(fmt.Sprintf("caches did not catch up with the server: %v", err))
	}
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
		cancel)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, q)
	ctx = schemaVersion.Set(widgetKey.Set(ctx, owner), version)
	state.Run(ctx, step)
}

// cached reports whether objs are exactly the server's gvr objects, at the
// same resourceVersions.
func cached[K metav1.Object](c *cluster, gvr schema.GroupVersionResource, objs []K) bool {
	list, err := c.client.Resource(gvr).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(list.Items) != len(objs) {
		return false
	}
	live := map[string]string{}
	for _, u := range list.Items {
		live[u.GetNamespace()+"/"+u.GetName()] = u.GetResourceVersion()
	}
	for _, o := range objs {
		if live[o.GetNamespace()+"/"+o.GetName()] != o.GetResourceVersion() {
			return false
		}
	}
	return true
}

// finish does what the Job controller does when a Job ends: it sets the
// Job's Complete or Failed condition.
func (c *cluster) finish(name string, condition batchv1.JobConditionType) {
	jobs := c.client.Resource(jobsGVR).Namespace("default")
	u, err := jobs.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		panic(err)
	}
	cond := map[string]any{"type": string(condition), "status": string(corev1.ConditionTrue)}
	u.Object["status"] = map[string]any{"conditions": []any{cond}}
	if _, err := jobs.UpdateStatus(context.Background(), u, metav1.UpdateOptions{}); err != nil {
		panic(err)
	}
}

// jobNames is the sorted names of the Jobs on the server.
func (c *cluster) jobNames() []string {
	list, err := c.client.Resource(jobsGVR).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		panic(err)
	}
	out := make([]string, 0, len(list.Items))
	for _, u := range list.Items {
		out = append(out, u.GetName())
	}
	slices.Sort(out)
	return out
}

// ownerOf is the key of a Widget in the default namespace.
func ownerOf(w *widget.Widget) types.NamespacedName {
	return types.NamespacedName{Namespace: "default", Name: w.Name}
}
