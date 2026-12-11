//go:build dsk

package dsk_test

import (
	"sync/atomic"
	"testing"
	"testing/synctest"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/authzed/controller-idioms/client/fake"
	dsk "github.com/authzed/controller-idioms/dsk"
	"github.com/authzed/controller-idioms/informers"
)

// Tick waits for the handlers of caches built by an informers.Set wired with
// d.WrapInformer, for the match-all selector and for a non-empty one, with no
// synctest.Wait in the test.
func TestWrapInformer_TickWaitsForSetHandlers(t *testing.T) {
	// The fake object tracker does not support the watchList protocol.
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")

	for name, sel := range map[string]labels.Selector{
		"everything": labels.Everything(),
		"selector":   labels.SelectorFromSet(labels.Set{"app": "x"}),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := runtime.NewScheme()
				if err := corev1.AddToScheme(s); err != nil {
					t.Fatal(err)
				}

				d := dsk.New(t)
				client := d.Dynamic(fake.NewClient(s))
				set := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer))
				cluster := informers.NewCluster(client)

				q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{}, dsk.Drained())
				defer q.ShutDown()

				cms := set.Watch[*corev1.ConfigMap](cluster, cmGVR, informers.WithSelector(sel))
				defer cms.Close()
				if _, err := cms.AddEventHandler(cache.ResourceEventHandlerFuncs{
					AddFunc: func(obj any) { q.Add(obj.(*corev1.ConfigMap).Name) },
				}); err != nil {
					t.Fatal(err)
				}

				var reconciles atomic.Int32
				go func() {
					for {
						key, quit := q.Get()
						if quit {
							return
						}
						reconciles.Add(1)
						q.Done(key)
					}
				}()

				ctx := t.Context()
				if !cms.WaitForSync(ctx) {
					t.Fatal("cache did not sync")
				}

				cm := testConfigMap("cm1")
				cm.SetLabels(map[string]string{"app": "x"})
				if _, err := client.Resource(cmGVR).Namespace("default").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
				d.TickUntilSteady(5)

				if got := reconciles.Load(); got != 1 {
					t.Fatalf("reconciles = %d, want 1", got)
				}

				if name == "selector" {
					// An object outside the selector produces no event: Tick
					// still returns and the reconcile count does not change.
					other := testConfigMap("cm2")
					other.SetLabels(map[string]string{"app": "y"})
					if _, err := client.Resource(cmGVR).Namespace("default").Create(ctx, other, metav1.CreateOptions{}); err != nil {
						t.Fatal(err)
					}
					d.TickUntilSteady(5)
					if got := reconciles.Load(); got != 1 {
						t.Fatalf("reconciles after non-matching create = %d, want 1", got)
					}
				}
			})
		})
	}
}
