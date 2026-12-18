package spawn

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/authzed/controller-idioms/informers"
)

func TestGoStopWaitsForRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cleanedUp atomic.Bool
		child := Go(t.Context(), func(ctx context.Context) {
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond)
			cleanedUp.Store(true)
		})

		child.Stop(t.Context())
		require.True(t, cleanedUp.Load(), "Stop must return only after run has finished")
	})
}

func TestGoStopIdempotent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cleanups atomic.Int32
		child := Go(t.Context(), func(ctx context.Context) {
			<-ctx.Done()
			cleanups.Add(1)
		})

		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { child.Stop(t.Context()) })
		}
		wg.Wait()
		child.Stop(t.Context())
		require.Equal(t, int32(1), cleanups.Load())
	})
}

func TestGoStopHonorsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		child := Go(t.Context(), func(context.Context) { <-release }) // ignores cancellation

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		child.Stop(ctx)
		require.Equal(t, time.Second, time.Since(start), "Stop returns when its context ends, even if run has not")
	})
}

// A reconcile pass's context is cancelled when the pass ends, and Ensure
// hands that context to Start. A child started from it must keep running:
// its lifetime belongs to the Registry, not to the pass.
func TestGoChildOutlivesThePassThatStartedIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
		registry := NewRegistry()
		var running atomic.Bool
		c := &Children[string]{
			owner:    ctxChildrenOwner,
			registry: registry,
			spec:     func(context.Context) (string, error) { return "v1", nil },
			start: func(ctx context.Context, _ string) (Child, error) {
				return Go(ctx, func(ctx context.Context) {
					running.Store(true)
					<-ctx.Done()
					running.Store(false)
				}), nil
			},
		}

		base, _ := newChildrenCtx(owner)
		pass, endPass := context.WithCancel(base)
		require.True(t, runNext(pass, t, c.Ensure()))
		endPass() // as the manager does when the pass ends
		synctest.Wait()
		require.True(t, running.Load(), "the child must outlive the pass that started it")

		registry.StopAll(t.Context())
		require.False(t, running.Load())
	})
}

func TestGoKeepsParentValues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type key struct{}
		parent := context.WithValue(t.Context(), key{}, "v")
		got := make(chan any, 1)
		child := Go(parent, func(ctx context.Context) { got <- ctx.Value(key{}); <-ctx.Done() })
		require.Equal(t, "v", <-got)
		child.Stop(t.Context())
	})
}

func TestRegistryStopAllStopsEveryChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry := NewRegistry()
		var stopped atomic.Int32
		for _, name := range []string{"a", "b", "c"} {
			registry.set(entryKey{owner: types.NamespacedName{Namespace: "ns", Name: name}}, Go(t.Context(), func(ctx context.Context) {
				<-ctx.Done()
				stopped.Add(1)
			}), "h")
		}
		registry.StopAll(t.Context())
		require.Equal(t, int32(3), stopped.Load())
		require.Empty(t, registry.Snapshot())
	})
}

func TestGoWithChildrenRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
		log := &callLog{}
		spec := "v1"
		registry := NewRegistry()
		defer registry.StopAll(context.Background())
		c := &Children[string]{
			owner:    ctxChildrenOwner,
			registry: registry,
			spec:     func(context.Context) (string, error) { return spec, nil },
			start: func(_ context.Context, s string) (Child, error) {
				log.add("start:" + s)
				return Go(t.Context(), func(ctx context.Context) {
					<-ctx.Done()
					log.add("stopped:" + s)
				}), nil
			},
		}

		ctx, _ := newChildrenCtx(owner)
		require.True(t, runNext(ctx, t, c.Ensure()))
		spec = "v2"
		require.True(t, runNext(ctx, t, c.Ensure()))
		require.Equal(t, []string{"start:v1", "stopped:v1", "start:v2"}, log.get())
	})
}

func TestGoStopDuringCacheSync(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	client := dynamicfake.NewSimpleDynamicClient(scheme)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		<-release
		return false, nil, nil
	})
	set := informers.NewSet()
	cluster := informers.NewCluster(client)
	opened := make(chan struct{})

	child := Go(t.Context(), func(ctx context.Context) {
		scope := set.Scope()
		defer scope.Close()
		cm := scope.Watch[*corev1.ConfigMap](cluster, corev1.SchemeGroupVersion.WithResource("configmaps"))
		close(opened)
		cm.WaitForSync(ctx) // never syncs: the list blocks
	})
	<-opened
	require.Len(t, set.Watches(), 1)

	child.Stop(t.Context())
	require.Empty(t, set.Watches(), "a child stopped before its caches synced leaves no watch open")
}
