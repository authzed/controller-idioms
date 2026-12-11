package graph_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	k8stesting "k8s.io/client-go/testing"

	"github.com/authzed/controller-idioms/adopt"
	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/graph"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// The owner lives on the local cluster in namespace "home"; what it owns
// lives on the remote cluster in namespace "target". Remote objects name
// their owner in labels, since an owner reference cannot cross clusters.
var crossConv = resource.Conventions{
	FieldManager:          "cross-controller",
	ManagedLabel:          "example.com/managed",
	OwnerAnnotationPrefix: "example.com/owned-by-",
	OwnerLabelKey:         "example.com/owner-name",
	OwnerNamespaceLabel:   "example.com/owner-namespace",
}

type crossFixture struct {
	local, remote dynamic.Interface
	set           *informers.Set
	owner         types.NamespacedName
}

func newCrossFixture(t *testing.T) *crossFixture {
	t.Helper()
	return &crossFixture{
		local:  clientfake.NewFakeDynamicClient(newGraphScheme(t)),
		remote: clientfake.NewFakeDynamicClient(newGraphScheme(t)),
		set:    informers.NewSet(),
		owner:  types.NamespacedName{Namespace: "home", Name: "owner-1"},
	}
}

// graph builds a Graph whose one Owns edge is a ConfigMap on the remote,
// through a Builder over set.
func (f *crossFixture) graph(set *informers.Set) (*graph.Graph, *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration]) {
	remote := graph.NewBuilder(set, informers.NewCluster(f.remote), f.remote, crossConv, informers.WithNamespace("target"))
	owner := f.owner
	r := remote.Resource[*corev1.ConfigMap](graphConfigMapGVR, func(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
		return applycorev1.ConfigMap(nn.Name, nn.Namespace)
	})
	edge := graph.Owns(component.NewManaged(r, ctxGraphOwner, "example.com/configmap-hash",
		func(context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			return applycorev1.ConfigMap("child", "target").
				WithLabels(crossConv.OwnerLabels(owner)).
				WithAnnotations(map[string]string{crossConv.OwnerAnnotationKey(owner): adopt.Owned}).
				WithData(map[string]string{"key": "value"}), nil
		}))
	return graph.Define(edge), r
}

func countWrites(client dynamic.Interface) int {
	n := 0
	for _, a := range client.(interface{ Actions() []k8stesting.Action }).Actions() {
		// CreateAction and UpdateAction have the same method set, so the
		// CreateAction case matches updates too.
		switch a.(type) {
		case k8stesting.PatchAction, k8stesting.CreateAction, k8stesting.DeleteAction:
			n++
		}
	}
	return n
}

func TestCrossClusterEnsureOwned(t *testing.T) {
	f := newCrossFixture(t)
	g, r := f.graph(f.set)
	t.Cleanup(f.set.Close)
	waitForGraphSync(t, r.Cache())

	ctx := ctxGraphOwner.WithValue(f.queueCtx(&queuefake.FakeInterface{}), f.owner)
	state.Run(ctx, state.Sequence(g.EnsureOwned()))

	got, err := f.remote.Resource(graphConfigMapGVR).Namespace("target").Get(t.Context(), "child", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "value", got.Object["data"].(map[string]any)["key"])
	require.Zero(t, countWrites(f.local), "nothing is written to the local cluster")

	// A second pass finds the child through the owner index, across the
	// namespace difference, and writes nothing.
	require.Eventually(t, func() bool { _, ok := r.Cache().Get("target", "child"); return ok }, 5*time.Second, 10*time.Millisecond)
	writes := countWrites(f.remote)
	state.Run(ctx, state.Sequence(g.EnsureOwned()))
	require.Equal(t, writes, countWrites(f.remote), "an unchanged child is not re-applied")
}

func TestCrossClusterRequeueByLabel(t *testing.T) {
	f := newCrossFixture(t)
	g, r := f.graph(f.set)
	t.Cleanup(f.set.Close)
	waitForGraphSync(t, r.Cache())
	keys := &keyLog{}
	require.NoError(t, g.WireRequeue(keys.add)) // default routing: the owner index

	f.createRemoteChild(t, "child", f.owner)
	require.Eventually(t, func() bool { return keys.has(f.owner) }, 5*time.Second, 10*time.Millisecond,
		"a change on the remote requeues the local owner")
}

func TestCrossClusterRequeueUnknownOwner(t *testing.T) {
	f := newCrossFixture(t)
	g, r := f.graph(f.set)
	t.Cleanup(f.set.Close)
	waitForGraphSync(t, r.Cache())
	keys := &keyLog{}
	require.NoError(t, g.WireRequeue(keys.add))

	missing := types.NamespacedName{Namespace: "home", Name: "gone"}
	f.createRemoteChild(t, "orphan", missing)
	require.Eventually(t, func() bool { return keys.has(missing) }, 5*time.Second, 10*time.Millisecond,
		"routing names the owner from the labels; whether it exists is the owner pipeline's question")
}

func TestCrossClusterScopeCloseUnwires(t *testing.T) {
	f := newCrossFixture(t)
	scope := f.set.Scope()
	g, r := f.graph(scope)
	waitForGraphSync(t, r.Cache())
	keys := &keyLog{}
	require.NoError(t, g.WireRequeue(keys.add))

	scope.Close()
	require.Empty(t, f.set.Watches())
	f.createRemoteChild(t, "after-close", f.owner)
	require.Never(t, func() bool { return keys.has(f.owner) }, 300*time.Millisecond, 10*time.Millisecond,
		"a closed scope's requeue wiring is gone")
}

func (f *crossFixture) queueCtx(q *queuefake.FakeInterface) context.Context {
	return queue.NewQueueOperationsCtx().WithValue(context.Background(), q)
}

func (f *crossFixture) createRemoteChild(t *testing.T, name string, owner types.NamespacedName) {
	t.Helper()
	cm := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "target", Name: name, Labels: crossConv.OwnerLabels(owner)},
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	require.NoError(t, err)
	_, err = f.remote.Resource(graphConfigMapGVR).Namespace("target").Create(t.Context(), &unstructured.Unstructured{Object: m}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// keyLog records the owners WireRequeue enqueues.
type keyLog struct {
	mu   sync.Mutex
	keys []types.NamespacedName
}

func (k *keyLog) add(nn types.NamespacedName) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys = append(k.keys, nn)
}

func (k *keyLog) has(nn types.NamespacedName) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, got := range k.keys {
		if got == nn {
			return true
		}
	}
	return false
}
