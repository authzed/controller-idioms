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

// enqueueCollector is a mutex-guarded recorder of enqueue calls, safe to
// share across the informer goroutines that drive WireRequeue's handlers.
type enqueueCollector struct {
	mu    sync.Mutex
	calls []types.NamespacedName
}

func (c *enqueueCollector) enqueue(nn types.NamespacedName) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, nn)
}

func (c *enqueueCollector) snapshot() []types.NamespacedName {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]types.NamespacedName, len(c.calls))
	copy(out, c.calls)
	return out
}

func (c *enqueueCollector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

// createGraphConfigMap creates cm through client's dynamic ConfigMap
// resource, converting it to unstructured first the way the fake dynamic
// client's Create expects (mirrors informers/lifecycle_test.go's
// toUnstructured).
func createGraphConfigMap(t *testing.T, client dynamic.Interface, cm *corev1.ConfigMap) {
	t.Helper()
	cm = cm.DeepCopy()
	cm.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	require.NoError(t, err)
	_, err = client.Resource(graphConfigMapGVR).Namespace(cm.Namespace).Create(
		context.Background(), &unstructured.Unstructured{Object: m}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// updateGraphConfigMap updates cm in place through client's dynamic
// ConfigMap resource.
func updateGraphConfigMap(t *testing.T, client dynamic.Interface, cm *corev1.ConfigMap) {
	t.Helper()
	cm = cm.DeepCopy()
	cm.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	require.NoError(t, err)
	_, err = client.Resource(graphConfigMapGVR).Namespace(cm.Namespace).Update(
		context.Background(), &unstructured.Unstructured{Object: m}, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// TestWireRequeueEnqueuesOwnerOnChildEvents verifies that WireRequeue wires
// an Owns edge's cache such that creating and updating a child object
// annotated as owned by f.owner enqueues f.owner, while a child object
// carrying no owner annotation never triggers an enqueue call.
func TestWireRequeueEnqueuesOwnerOnChildEvents(t *testing.T) {
	f := newGraphFixture(t)

	g := graph.Define(graph.Owns(f.managed))

	collector := &enqueueCollector{}
	require.NoError(t, g.WireRequeue(collector.enqueue))

	owned := &corev1.ConfigMap{
		Namespace:   f.owner.Namespace,
		Name:        "child-with-owner",
		Annotations: map[string]string{f.conv.OwnerAnnotationKey(f.owner): adopt.Owned},
	}
	createGraphConfigMap(t, f.client, owned)

	require.Eventually(t, func() bool {
		calls := collector.snapshot()
		return len(calls) == 1 && calls[0] == f.owner
	}, 5*time.Second, 10*time.Millisecond, "create of an owner-annotated child should enqueue its owner")

	owned.Data = map[string]string{"k": "v"}
	updateGraphConfigMap(t, f.client, owned)

	require.Eventually(t, func() bool {
		return collector.count() == 2
	}, 5*time.Second, 10*time.Millisecond, "update of an owner-annotated child should enqueue its owner again")

	unowned := &corev1.ConfigMap{
		Namespace: f.owner.Namespace,
		Name:      "child-without-owner",
	}
	createGraphConfigMap(t, f.client, unowned)

	require.Never(t, func() bool {
		return collector.count() != 2
	}, 500*time.Millisecond, 25*time.Millisecond, "a child with no owner annotation must not enqueue anything")
}

// TestWireRequeueMultiOwnerDedupe verifies that a single child object
// annotated as owned by two distinct owners enqueues each owner exactly
// once for the one create event, with no duplicate enqueue calls.
func TestWireRequeueMultiOwnerDedupe(t *testing.T) {
	f := newGraphFixture(t)

	g := graph.Define(graph.Owns(f.managed))

	collector := &enqueueCollector{}
	require.NoError(t, g.WireRequeue(collector.enqueue))

	secondOwner := types.NamespacedName{Namespace: f.owner.Namespace, Name: "owner-2"}
	multiOwned := &corev1.ConfigMap{
		Namespace: f.owner.Namespace,
		Name:      "multi-owned-child",
		Annotations: map[string]string{
			f.conv.OwnerAnnotationKey(f.owner):     adopt.Owned,
			f.conv.OwnerAnnotationKey(secondOwner): adopt.Owned,
		},
	}
	createGraphConfigMap(t, f.client, multiOwned)

	require.Eventually(t, func() bool {
		return collector.count() == 2
	}, 5*time.Second, 10*time.Millisecond, "one event with two distinct owners should enqueue twice")

	require.Never(t, func() bool {
		return collector.count() != 2
	}, 500*time.Millisecond, 25*time.Millisecond, "no further enqueue calls should follow the one create event")

	require.ElementsMatch(t, []types.NamespacedName{f.owner, secondOwner}, collector.snapshot(),
		"each distinct owner should be enqueued exactly once, with no duplicates")
}

// TestWireRequeueStopsAfterCacheClose verifies that closing the
// informers.Cache backing a wired edge deregisters its requeue handlers:
// object creates after Close must not enqueue anything (mirrors
// informers.TestCloseDeregistersHandlers).
func TestWireRequeueStopsAfterCacheClose(t *testing.T) {
	f := newGraphFixture(t)

	g := graph.Define(graph.Owns(f.managed))

	collector := &enqueueCollector{}
	require.NoError(t, g.WireRequeue(collector.enqueue))

	before := &corev1.ConfigMap{
		Namespace:   f.owner.Namespace,
		Name:        "before-close",
		Annotations: map[string]string{f.conv.OwnerAnnotationKey(f.owner): adopt.Owned},
	}
	createGraphConfigMap(t, f.client, before)

	require.Eventually(t, func() bool {
		return collector.count() == 1
	}, 5*time.Second, 10*time.Millisecond, "create before Close should enqueue normally")

	f.managed.Resource().Cache().Close()

	after := &corev1.ConfigMap{
		Namespace:   f.owner.Namespace,
		Name:        "after-close",
		Annotations: map[string]string{f.conv.OwnerAnnotationKey(f.owner): adopt.Owned},
	}
	createGraphConfigMap(t, f.client, after)

	require.Never(t, func() bool {
		return collector.count() != 1
	}, 500*time.Millisecond, 25*time.Millisecond, "creates after the edge's cache is closed must not enqueue")
}

// TestWireRequeueNilCacheErrors verifies that WireRequeue returns a
// descriptive error, naming the offending edge's kind, when an edge is
// built from a Resource whose cache is nil (an index-only Resource, per
// resource.New's doc comment).
func TestWireRequeueNilCacheErrors(t *testing.T) {
	f := newGraphFixture(t)

	indexOnlyResource := resource.New[*corev1.ConfigMap](f.conv, nil, f.client, graphConfigMapGVR,
		func(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
			return applycorev1.ConfigMap(nn.Name, nn.Namespace)
		})

	nilCacheManaged := component.NewManaged(indexOnlyResource, ctxGraphOwner, f.hashKey,
		func(_ context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			return applycorev1.ConfigMap("unused", f.owner.Namespace), nil
		})

	g := graph.Define(graph.Owns(nilCacheManaged))

	err := g.WireRequeue(func(types.NamespacedName) {})
	require.Error(t, err)
	require.ErrorContains(t, err, "Owns[*v1.ConfigMap]")
	require.ErrorContains(t, err, "cache is nil")
}

// TestWatchesWiresOnly verifies that a Watches edge contributes nothing to
// the reconcile pipeline but still routes its kind's events to the owner.
func TestWatchesWiresOnly(t *testing.T) {
	f := newGraphFixture(t)

	g := graph.Define(graph.Watches(f.managed.Resource()))

	fakeQueue := &queuefake.FakeInterface{}
	state.Run(f.baseCtx(fakeQueue), state.Sequence(g.Steps(), queue.Done))
	state.Run(f.baseCtx(fakeQueue), state.Sequence(g.EnsureOwned(), queue.Done))
	state.Run(f.baseCtx(fakeQueue), state.Sequence(g.Adopt(), queue.Done))
	require.Equal(t, 3, fakeQueue.DoneCallCount())
	require.Empty(t, listGraphConfigMaps(t, f.client, f.owner.Namespace).Items)
	require.Empty(t, getGraphSecret(t, f.client, f.adoptee).GetLabels())

	collector := &enqueueCollector{}
	require.NoError(t, g.WireRequeue(collector.enqueue))

	createGraphConfigMap(t, f.client, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   f.owner.Namespace,
			Name:        "watched",
			Annotations: map[string]string{f.conv.OwnerAnnotationKey(f.owner): adopt.Owned},
		},
	})

	require.Eventually(t, func() bool {
		calls := collector.snapshot()
		return len(calls) == 1 && calls[0] == f.owner
	}, 5*time.Second, 10*time.Millisecond)
}

// TestWireRequeueRouteBy verifies that RouteBy replaces the edge's owner
// index for routing: the index names owner A, RouteBy names B, and only B
// is enqueued.
func TestWireRequeueRouteBy(t *testing.T) {
	f := newGraphFixture(t)

	g := graph.Define(graph.Owns(f.managed))

	routed := types.NamespacedName{Namespace: f.owner.Namespace, Name: "owner-b"}
	var sawName string
	var mu sync.Mutex
	collector := &enqueueCollector{}
	require.NoError(t, g.WireRequeue(collector.enqueue, graph.RouteBy(func(o metav1.Object) []string {
		mu.Lock()
		sawName = o.GetName()
		mu.Unlock()
		return []string{routed.String()}
	})))

	createGraphConfigMap(t, f.client, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   f.owner.Namespace,
			Name:        "routed-child",
			Annotations: map[string]string{f.conv.OwnerAnnotationKey(f.owner): adopt.Owned},
		},
	})

	require.Eventually(t, func() bool {
		calls := collector.snapshot()
		return len(calls) == 1 && calls[0] == routed
	}, 5*time.Second, 10*time.Millisecond)
	require.Never(t, func() bool {
		return collector.count() != 1
	}, 500*time.Millisecond, 25*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "routed-child", sawName)
}

// TestWireRequeueSharedCacheOneHandler verifies that edges whose Resources
// share one cache (from Builder.Shared) register one handler: an event
// naming owner X under both conventions enqueues X exactly once.
func TestWireRequeueSharedCacheOneHandler(t *testing.T) {
	client := clientfake.NewFakeDynamicClient(newGraphScheme(t))
	set := informers.NewSet()
	cluster := informers.NewCluster(client)

	convA := resource.Conventions{FieldManager: "a", ManagedLabel: "example.com/managed", OwnerAnnotationPrefix: "a.example.com/owned-by-"}
	convB := resource.Conventions{FieldManager: "b", ManagedLabel: "example.com/managed", OwnerAnnotationPrefix: "b.example.com/owned-by-"}

	b := graph.NewBuilder(set, cluster, client, convA)
	rs := b.Shared[*corev1.Secret, *applycorev1.SecretApplyConfiguration](graphSecretGVR, newGraphSecretPatch, convA, convB)
	require.Len(t, rs, 2)
	t.Cleanup(rs[0].Cache().Close)
	waitForGraphSync(t, rs[0].Cache())

	g := graph.Define(
		graph.References(adopt.New(rs[0], ctxGraphOwner, ctxGraphAdoptee, ctxGraphAdopted)),
		graph.Watches(rs[1]),
	)

	collector := &enqueueCollector{}
	require.NoError(t, g.WireRequeue(collector.enqueue))

	owner := types.NamespacedName{Namespace: "ns", Name: "x"}
	createGraphSecret(t, client, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: owner.Namespace,
			Name:      "both",
			Annotations: map[string]string{
				convA.OwnerAnnotationKey(owner): adopt.Owned,
				convB.OwnerAnnotationKey(owner): adopt.Owned,
			},
		},
	})

	require.Eventually(t, func() bool {
		return collector.count() == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.Never(t, func() bool {
		return collector.count() != 1
	}, 500*time.Millisecond, 25*time.Millisecond, "a shared cache must enqueue each owner once per event")
	require.Equal(t, []types.NamespacedName{owner}, collector.snapshot())
}

// TestWireRequeueSharedCacheUnionRouting verifies that a shared cache's
// handler routes by every edge's index: owner X under convA and owner Y
// under convB are each enqueued exactly once.
func TestWireRequeueSharedCacheUnionRouting(t *testing.T) {
	client := clientfake.NewFakeDynamicClient(newGraphScheme(t))
	set := informers.NewSet()
	cluster := informers.NewCluster(client)

	convA := resource.Conventions{FieldManager: "a", ManagedLabel: "example.com/managed", OwnerAnnotationPrefix: "a.example.com/owned-by-"}
	convB := resource.Conventions{FieldManager: "b", ManagedLabel: "example.com/managed", OwnerAnnotationPrefix: "b.example.com/owned-by-"}

	b := graph.NewBuilder(set, cluster, client, convA)
	rs := b.Shared[*corev1.Secret, *applycorev1.SecretApplyConfiguration](graphSecretGVR, newGraphSecretPatch, convA, convB)
	t.Cleanup(rs[0].Cache().Close)
	waitForGraphSync(t, rs[0].Cache())

	g := graph.Define(graph.Watches(rs[0]), graph.Watches(rs[1]))

	collector := &enqueueCollector{}
	require.NoError(t, g.WireRequeue(collector.enqueue))

	ownerX := types.NamespacedName{Namespace: "ns", Name: "x"}
	ownerY := types.NamespacedName{Namespace: "ns", Name: "y"}
	createGraphSecret(t, client, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns",
			Name:      "split",
			Annotations: map[string]string{
				convA.OwnerAnnotationKey(ownerX): adopt.Owned,
				convB.OwnerAnnotationKey(ownerY): adopt.Owned,
			},
		},
	})

	require.Eventually(t, func() bool {
		return collector.count() == 2
	}, 5*time.Second, 10*time.Millisecond)
	require.Never(t, func() bool {
		return collector.count() != 2
	}, 500*time.Millisecond, 25*time.Millisecond)
	require.ElementsMatch(t, []types.NamespacedName{ownerX, ownerY}, collector.snapshot())
}

func newGraphSecretPatch(nn types.NamespacedName) *applycorev1.SecretApplyConfiguration {
	return applycorev1.Secret(nn.Name, nn.Namespace)
}

func createGraphSecret(t *testing.T, client dynamic.Interface, s *corev1.Secret) {
	t.Helper()
	s = s.DeepCopy()
	s.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(s)
	require.NoError(t, err)
	_, err = client.Resource(graphSecretGVR).Namespace(s.Namespace).Create(
		context.Background(), &unstructured.Unstructured{Object: m}, metav1.CreateOptions{})
	require.NoError(t, err)
}
