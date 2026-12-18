package finalizer_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/client"
	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/finalizer"
	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/state"
)

var widgetKey = ctxkey.New[*widget.Widget]()

// The first pass adds the finalizer, so the Widget cannot vanish before its
// backups are deleted. Once the Widget is deleted, the next pass runs the
// teardown steps, then removes the finalizer, and the API server lets the
// Widget go. The steps after Finalize run only while the Widget is live.
func Example() {
	ctx := context.Background()
	cluster := newCluster(widget.New("nightly"))
	cleanup := finalizer.New[*widget.Widget](cluster, widget.GVR, widget.GVK, "example.authzed.com/cleanup")

	pass := state.Sequence(
		finalizer.SetFinalizer(widgetKey, cleanup.Add),
		finalizer.Finalize(widgetKey, cleanup.Remove, state.Do(deleteBackups)),
		state.Do(reconcile),
		queue.Done,
	)

	run(cluster, "nightly", pass)
	fmt.Println("finalizers:", widgets(cluster).MustGet(ctx, "nightly").Finalizers)

	_ = cluster.Resource(widget.GVR).Delete(ctx, "nightly", metav1.DeleteOptions{})
	run(cluster, "nightly", pass)
	_, err := widgets(cluster).Get(ctx, "", "nightly", metav1.GetOptions{})
	fmt.Println("gone:", apierrors.IsNotFound(err))

	// Output:
	// reconciling
	// queue: done
	// finalizers: [example.authzed.com/cleanup]
	// deleting backups
	// queue: done
	// gone: true
}

// A teardown step that cannot finish requeues the pass. Finalize stops
// there and keeps the finalizer, so the Widget stays until a later pass
// gets through every teardown step. Here the lookup of the backups fails.
func ExampleFinalize_teardownFails() {
	ctx := context.Background()
	w := widget.New("nightly")
	w.Finalizers = []string{"example.authzed.com/cleanup"}
	cluster := newCluster(w)
	cleanup := finalizer.New[*widget.Widget](cluster, widget.GVR, widget.GVK, "example.authzed.com/cleanup")

	listBackupsFails := queue.RequeueErr(errors.New("listing backups: connection refused"))
	pass := finalizer.Finalize(widgetKey, cleanup.Remove, listBackupsFails, state.Do(deleteBackups))

	_ = cluster.Resource(widget.GVR).Delete(ctx, "nightly", metav1.DeleteOptions{})
	run(cluster, "nightly", pass)
	fmt.Println("finalizers:", widgets(cluster).MustGet(ctx, "nightly").Finalizers)

	// Output:
	// queue: requeue (rate-limited)
	// queue error: listing backups: connection refused
	// finalizers: [example.authzed.com/cleanup]
}

func deleteBackups(ctx context.Context) context.Context {
	fmt.Println("deleting backups")
	return ctx
}

func reconcile(ctx context.Context) context.Context {
	fmt.Println("reconciling")
	return ctx
}

// run reads the named Widget, as an informer would hand it to a controller,
// and runs the pass on it with a queue that prints what the pass tells it.
func run(cluster dynamic.Interface, name string, pass state.NewStep) {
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

	w := widgets(cluster).MustGet(ctx, name)
	state.Run(widgetKey.Set(ctx, w), pass)
	if err := q.Error(); err != nil {
		fmt.Println("queue error:", err)
	}
}

// newCluster is a fake API server holding objs. Like a real one, it keeps a
// deleted object until its finalizers are removed.
func newCluster(objs ...runtime.Object) dynamic.Interface {
	scheme := runtime.NewScheme()
	if err := widget.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return fake.NewClient(scheme, fake.WithObjects(objs...), fake.WithAPIServerSemantics())
}

type widgetClient struct{ client.Typed[*widget.Widget] }

func widgets(cluster dynamic.Interface) widgetClient {
	return widgetClient{client.For[*widget.Widget](cluster, widget.GVR)}
}

func (c widgetClient) MustGet(ctx context.Context, name string) *widget.Widget {
	w, err := c.Get(ctx, "", name, metav1.GetOptions{})
	if err != nil {
		panic(err)
	}
	return w
}
