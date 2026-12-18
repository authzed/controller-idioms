package graph

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/controller-idioms/adopt"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// routeOutcomeCollector is a mutex-guarded recorder of state.Outcome
// values, safe to install as ambient middleware and share across routing
// runs that may fire concurrently from different informer goroutines.
type routeOutcomeCollector struct {
	mu       sync.Mutex
	outcomes []state.Outcome
}

func (c *routeOutcomeCollector) record(ctx context.Context, o state.Outcome) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outcomes = append(c.outcomes, o)
	return ctx
}

func (c *routeOutcomeCollector) snapshot() []state.Outcome {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]state.Outcome, len(c.outcomes))
	copy(out, c.outcomes)
	return out
}

// TestRouteEventReportsPerEventOutcomes proves the payoff of routing events
// through a state pipeline rather than a raw callback: ambient middleware
// installed on the base ctx that feeds routeEvent -- the same mechanism
// wireOwnerRequeue drives every real event through -- observes each routing
// step's Outcome, and each event ends in exactly one termination,
// discriminated by RecordTermination's Detail ("routed" for an event whose
// object names an owner, "dropped" for one that names none). A hand-rolled
// event handler has no equivalent hook; getting this observability there
// would mean instrumenting each handler by hand.
func TestRouteEventReportsPerEventOutcomes(t *testing.T) {
	conv := resource.Conventions{OwnerAnnotationPrefix: "example.com/owned-by-"}
	idx := informers.Index[*corev1.ConfigMap]{
		Name: "test-owner-index",
		Fn:   func(k *corev1.ConfigMap) []string { return conv.OwnerKeys(k) },
	}

	var enqueued []types.NamespacedName
	enqueue := func(nn types.NamespacedName) { enqueued = append(enqueued, nn) }

	pipeline := routingPipeline(idx.Fn, enqueue)

	collector := &routeOutcomeCollector{}
	baseCtx := state.WithAmbientMiddleware(context.Background(), state.AfterOutcome(collector.record))

	owner := types.NamespacedName{Namespace: "ns", Name: "owner-1"}
	owned := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   owner.Namespace,
			Name:        "owned-child",
			Annotations: map[string]string{conv.OwnerAnnotationKey(owner): adopt.Owned},
		},
	}
	routeEvent(baseCtx, pipeline, owned)

	unowned := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: owner.Namespace,
			Name:      "unowned-child",
		},
	}
	routeEvent(baseCtx, pipeline, unowned)

	// The owned event passes fromEvent and routeToOwner and terminates in
	// enqueueOwners; the unowned one passes fromEvent and terminates in
	// routeToOwner. No step reports a termination without its detail.
	require.Equal(t, []state.Outcome{
		{Kind: state.OutcomeContinued},
		{Kind: state.OutcomeContinued},
		{Kind: state.OutcomeTerminated, Detail: "routed"},
		{Kind: state.OutcomeContinued},
		{Kind: state.OutcomeTerminated, Detail: "dropped"},
	}, collector.snapshot())
	require.Equal(t, []types.NamespacedName{owner}, enqueued)
}
