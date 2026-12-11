package jobgate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	clientgotesting "k8s.io/client-go/testing"

	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// fixture is a fake dynamic client seeded with objects, an informer Set
// over it, and a fake queue wired into the context each run uses.
type fixture struct {
	t       *testing.T
	client  dynamic.Interface
	cluster *informers.Cluster
	set     *informers.Set
	queue   *queuefake.FakeInterface
}

func newFixture(t *testing.T, scheme *runtime.Scheme, objs ...runtime.Object) *fixture {
	t.Helper()
	client := clientfake.NewFakeDynamicClient(scheme, objs...)
	return &fixture{
		t:       t,
		client:  client,
		cluster: informers.NewCluster(client),
		set:     informers.NewSet(),
		queue:   &queuefake.FakeInterface{},
	}
}

func (f *fixture) Client() dynamic.Interface       { return f.client }
func (f *fixture) Queue() *queuefake.FakeInterface { return f.queue }
func (f *fixture) Actions() []clientgotesting.Action {
	return f.client.(clientgotesting.FakeClient).Actions()
}

// NewResource builds a Resource over a synced Cache with the owner index
// installed. The Cache is closed when the test ends.
func (f *fixture) NewResource[K informers.Object, A resource.Adoptable[A]](
	conv resource.Conventions,
	gvr schema.GroupVersionResource,
	newPatch func(types.NamespacedName) A,
) *resource.Resource[K, A] {
	f.t.Helper()
	idx := resource.New[K](conv, nil, f.client, gvr, newPatch).OwnerIndex()
	cache := f.set.Watch[K](f.cluster, gvr, informers.WithIndex(idx))
	f.t.Cleanup(cache.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(f.t, cache.WaitForSync(ctx), "informer for %s did not sync", gvr)
	return resource.New(conv, cache, f.client, gvr, newPatch)
}

// Run runs steps in sequence with the fake queue in the context.
func (f *fixture) Run(steps ...state.NewStep) result {
	ctx := queue.NewQueueOperationsCtx().WithValue(f.t.Context(), f.queue)
	state.Run(ctx, state.Sequence(steps...))
	return result{f}
}

// result checks how the runs on a fixture ended, by the fake queue's calls.
type result struct{ f *fixture }

func (r result) total() (done, requeues int) {
	q := r.f.queue
	return q.DoneCallCount(), q.RequeueCallCount() + q.RequeueAfterCallCount() + q.RequeueErrCallCount() + q.RequeueAPIErrCallCount()
}

// RequireDone fails t unless the queue saw exactly one Done and no requeue.
func (r result) RequireDone(t *testing.T) {
	t.Helper()
	done, requeues := r.total()
	require.Equal(t, 1, done, "Done calls")
	require.Zero(t, requeues, "requeue calls")
}

// RequireContinued fails t unless the steps ran off the end with no Done
// and no requeue.
func (r result) RequireContinued(t *testing.T) {
	t.Helper()
	done, requeues := r.total()
	require.Zero(t, done, "Done calls")
	require.Zero(t, requeues, "requeue calls")
}
