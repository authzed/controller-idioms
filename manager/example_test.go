package manager_test

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	"github.com/authzed/controller-idioms/cachekeys"
	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/manager"
	"github.com/authzed/controller-idioms/queue"
)

// NewOwnedController needs no v1 registry: just a sync func. WithQueue hands
// it a queue of your own, so a test can feed it keys directly.
func ExampleNewOwnedController() {
	reconciled := make(chan string)
	controller := manager.NewOwnedController(
		logr.Discard(), "widgets", widget.GVR, queue.NewQueueOperationsCtx(), record.NewBroadcaster(),
		func(_ context.Context, _ schema.GroupVersionResource, namespace, name string) {
			reconciled <- namespace + "/" + name
		},
		manager.WithQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())),
	)

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		controller.Start(ctx, 1)
	}()

	controller.Queue.Add(cachekeys.GVRMetaNamespaceKeyer(widget.GVR, "default/my-widget"))
	fmt.Println("reconciled", <-reconciled)

	cancel()
	<-stopped
	// Output: reconciled default/my-widget
}
