package spawn_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/spawn"
	"github.com/authzed/controller-idioms/state"
)

var (
	// owner holds the object a pass is for.
	owner = ctxkey.New[types.NamespacedName]()
	// version holds that object's spec: the version its child should run.
	version = ctxkey.New[string]()
)

// A region controller runs for each owner. Ensure starts one, leaves it
// alone while the owner's spec is unchanged, and restarts it when the spec
// changes. Teardown stops it. The child outlives the pass that started it:
// it runs until Ensure or Teardown stops it.
func Example() {
	regions := spawn.NewChildren(owner, spawn.NewRegistry(), currentVersion,
		func(ctx context.Context, v string) (spawn.Child, error) {
			name := owner.MustValue(ctx).Name
			fmt.Println("start", name, v)
			return spawn.Go(ctx, func(ctx context.Context) {
				<-ctx.Done() // a real child runs its controller here
				fmt.Println("stop", name, v)
			}), nil
		})

	reconcile(regions.Ensure(), "a", "v1")
	reconcile(regions.Ensure(), "a", "v1") // same spec: nothing to do
	reconcile(regions.Ensure(), "a", "v2")
	reconcile(regions.Teardown(), "a", "v2")

	// Output:
	// start a v1
	// stop a v1
	// start a v2
	// stop a v2
}

// An owner runs two kinds of children, each with its own Registry. Backups
// cannot start, but metrics still does, and the pass requeues with the
// backups error. The next pass retries only backups: metrics is already
// running.
func ExampleEnsureAll() {
	backups := spawn.NewChildren(owner, spawn.NewRegistry(), currentVersion,
		func(context.Context, string) (spawn.Child, error) {
			return nil, errors.New("no backup bucket configured")
		})
	running := spawn.NewRegistry()
	metrics := spawn.NewChildren(owner, running, currentVersion, startChild("metrics"))
	defer running.StopAll(context.Background())

	reconcile(spawn.EnsureAll(backups, metrics), "a", "v1")
	reconcile(spawn.EnsureAll(backups, metrics), "a", "v1")

	// Output:
	// start metrics a v1
	// requeue: no backup bucket configured
	// requeue: no backup bucket configured
	// stop metrics a v1
}

// Children outlive the passes that start them, so a controller stops the
// ones still running when it shuts down. Snapshot lists them.
func ExampleRegistry_StopAll() {
	registry := spawn.NewRegistry()
	regions := spawn.NewChildren(owner, registry, currentVersion, startChild("region"))

	reconcile(regions.Ensure(), "a", "v1")
	fmt.Println("running:", len(registry.Snapshot()), registry.Snapshot()[0].Owner)

	registry.StopAll(context.Background())
	fmt.Println("running:", len(registry.Snapshot()))

	// Output:
	// start region a v1
	// running: 1 default/a
	// stop region a v1
	// running: 0
}

// currentVersion is a NewChildren spec: the version the owner asks for.
func currentVersion(ctx context.Context) (string, error) {
	return version.MustValue(ctx), nil
}

// startChild returns a NewChildren start that runs a child of the given kind
// until it is stopped.
func startChild(kind string) func(context.Context, string) (spawn.Child, error) {
	return func(ctx context.Context, v string) (spawn.Child, error) {
		name := owner.MustValue(ctx).Name
		fmt.Println("start", kind, name, v)
		return spawn.Go(ctx, func(ctx context.Context) {
			<-ctx.Done()
			fmt.Println("stop", kind, name, v)
		}), nil
	}
}

// reconcile runs one pass of step for the owner default/name whose spec asks
// for version v, and prints the error the pass requeued with, if any.
func reconcile(step state.NewStep, name, v string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := queue.NewOperations(func() {}, func(time.Duration) {}, cancel)
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, q)
	ctx = owner.Set(ctx, types.NamespacedName{Namespace: "default", Name: name})
	ctx = version.Set(ctx, v)
	state.Run(ctx, step)
	if err := q.Error(); err != nil {
		fmt.Println("requeue:", err)
	}
}
