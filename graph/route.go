package graph

import (
	"context"

	"k8s.io/apimachinery/pkg/types"
	kcache "k8s.io/client-go/tools/cache"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/state"
)

// Event routing is the state algebra instantiated at a second level. A
// routing pipeline runs once per informer event, run to completion, just as
// (*Graph).Steps runs once per reconcile key: fromEvent normalizes the
// event, routeToOwner decides which owner it concerns, and enqueueOwners —
// the pipeline's terminal — enqueues that owner's key. The workqueue is what
// couples the two levels: routing's terminal produces the keys the
// reconcile pipeline consumes.

// eventObjectKey holds the routing pipeline's event object as it is
// refined: routeEvent sets it to the raw value AddFunc, UpdateFunc, or
// DeleteFunc hand the informer callback, and fromEvent overwrites it with
// the tombstone-unwrapped, type-checked value once validated. It is typed
// any (rather than the edge's kind K) because one package-level key is
// shared by every edge's routing pipeline, each instantiated over its own K.
var eventObjectKey = ctxkey.New[any]()

// ownerKeysKey holds the deduplicated owner keys routeToOwner computes from
// the event object, ready for enqueueOwners to enqueue one at a time.
var ownerKeysKey = ctxkey.New[[]types.NamespacedName]()

// fromEvent returns the routing pipeline's first step: it reads the raw
// event object routeEvent placed at eventObjectKey, unwraps a
// cache.DeletedFinalStateUnknown tombstone to the object it last observed,
// and type-checks the result against K. An object that is neither K nor a
// tombstone wrapping one is not a case the Watch path produces (the
// informer's TransformFunc converts every stored entry to K), but fromEvent
// terminates rather than assuming it: state.RecordTermination(ctx,
// "dropped", nil), then end the pipeline.
func fromEvent[K informers.Object]() state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		obj, _ := eventObjectKey.Value(ctx)
		if deleted, ok := obj.(kcache.DeletedFinalStateUnknown); ok {
			obj = deleted.Obj
		}
		k, ok := obj.(K)
		if !ok {
			state.RecordTermination(ctx, "dropped", nil)
			return nil
		}
		return state.Continue(eventObjectKey.Set(ctx, k), next)
	})
}

// routeToOwner dedupes idxFn's keys for the event object into ownerKeysKey, or records "dropped" if there are none.
func routeToOwner[K informers.Object](idxFn func(K) []string) state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		obj, _ := eventObjectKey.Value(ctx)
		k, ok := obj.(K)
		if !ok {
			state.RecordTermination(ctx, "dropped", nil)
			return nil
		}

		seen := make(map[types.NamespacedName]struct{})
		var owners []types.NamespacedName
		for _, key := range idxFn(k) {
			namespace, name, err := kcache.SplitMetaNamespaceKey(key)
			if err != nil {
				continue
			}
			nn := types.NamespacedName{Namespace: namespace, Name: name}
			if _, dup := seen[nn]; dup {
				continue
			}
			seen[nn] = struct{}{}
			owners = append(owners, nn)
		}

		if len(owners) == 0 {
			state.RecordTermination(ctx, "dropped", nil)
			return nil
		}

		return state.Continue(ownerKeysKey.Set(ctx, owners), next)
	})
}

// enqueueOwners returns the routing pipeline's terminal step: it calls
// enqueue once per owner routeToOwner found, then records "routed" as this
// run's termination detail. This is the coupling boundary to the level-1
// reconcile pipeline — enqueue is typically a workqueue.Add closure, and
// nothing downstream of it runs inside this routing run.
func enqueueOwners(enqueue func(types.NamespacedName)) state.NewStep {
	return state.NewTerminalStepFunc(func(ctx context.Context) {
		owners, _ := ownerKeysKey.Value(ctx)
		for _, nn := range owners {
			enqueue(nn)
		}
		state.RecordTermination(ctx, "routed", nil)
	})
}

// routingPipeline builds one cache handler's stateless per-event pipeline, safe for concurrent runs.
func routingPipeline[K informers.Object](ownerKeys func(K) []string, enqueue func(types.NamespacedName)) state.NewStep {
	return state.Sequence(fromEvent[K](), routeToOwner[K](ownerKeys), enqueueOwners(enqueue))
}

// routeEvent runs pipeline once for a single informer event. obj is the raw
// value AddFunc, UpdateFunc, or DeleteFunc hand the informer callback (see
// fromEvent for how it is normalized). baseCtx is the base every event's ctx
// derives from; routeEvent sets the raw event object on it and runs the
// pipeline. Each routing step applies the ambient middleware registered on
// baseCtx (state.WithAmbientMiddleware) around itself, as a step in the
// reconcile pipeline does; wrapping the whole pipeline again would add a
// bracket around the run whose outcome carries no detail.
//
// Concurrency: informer callbacks for different kinds, and different events
// of the same kind, run concurrently. routeEvent derives a fresh ctx from
// baseCtx on every call and never mutates baseCtx itself, so concurrent
// calls sharing one baseCtx and one pipeline value share no mutable state.
func routeEvent(baseCtx context.Context, pipeline state.NewStep, obj any) {
	eventCtx := eventObjectKey.Set(baseCtx, obj)
	state.Run(eventCtx, pipeline)
}
