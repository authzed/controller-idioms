package spawn

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/informers"
)

var configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

// fanOut is a parent watching a shared kind, with children that each watch
// it through their own scope and count the adds they see.
type fanOut struct {
	client   dynamic.Interface
	set      *informers.Set
	cluster  *informers.Cluster
	children []Child
	adds     []*atomic.Int32
}

func newFanOut(t *testing.T, n int) *fanOut {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	client := dynamicfake.NewSimpleDynamicClient(scheme)
	f := &fanOut{client: client, set: informers.NewSet(), cluster: informers.NewCluster(client)}
	parent := f.set.Watch[*corev1.ConfigMap](f.cluster, configMapsGVR)
	t.Cleanup(parent.Close)

	for range n {
		adds := &atomic.Int32{}
		synced := make(chan struct{})
		f.adds = append(f.adds, adds)
		f.children = append(f.children, Go(t.Context(), func(ctx context.Context) {
			scope := f.set.Scope()
			defer scope.Close()
			cm := scope.Watch[*corev1.ConfigMap](f.cluster, configMapsGVR)
			reg, err := cm.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: func(any) { adds.Add(1) }})
			require.NoError(t, err)
			cache.WaitForCacheSync(ctx.Done(), reg.HasSynced)
			close(synced)
			<-ctx.Done()
		}))
		<-synced
	}
	t.Cleanup(func() {
		for _, c := range f.children {
			c.Stop(context.Background())
		}
	})
	return f
}

func (f *fanOut) create(t *testing.T, name string) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("v1")
	u.SetKind("ConfigMap")
	u.SetNamespace("default")
	u.SetName(name)
	_, err := f.client.Resource(configMapsGVR).Namespace("default").Create(t.Context(), u, metav1.CreateOptions{})
	require.NoError(t, err)
}

func (f *fanOut) holders(t *testing.T) int {
	t.Helper()
	watches := f.set.Watches()
	require.Len(t, watches, 1, "every child shares the parent's one informer")
	return watches[0].Holders
}

func TestFanOutReachesEveryChild(t *testing.T) {
	f := newFanOut(t, 3)
	require.Equal(t, 4, f.holders(t))

	f.create(t, "one")
	for i, adds := range f.adds {
		require.Eventually(t, func() bool { return adds.Load() == 1 }, 5*time.Second, 10*time.Millisecond, "child %d", i)
	}
}

func TestFanOutStopsWithChild(t *testing.T) {
	f := newFanOut(t, 3)
	f.children[0].Stop(t.Context())
	require.Equal(t, 3, f.holders(t))

	f.create(t, "after-stop")
	for i, adds := range f.adds[1:] {
		require.Eventually(t, func() bool { return adds.Load() == 1 }, 5*time.Second, 10*time.Millisecond, "child %d", i+1)
	}
	require.Never(t, func() bool { return f.adds[0].Load() > 0 }, 300*time.Millisecond, 10*time.Millisecond,
		"a stopped child's handler must not fire")
}
