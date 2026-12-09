package status

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// Handle is the status of one object, with K fixed when the Handle is made,
// so Update takes a func(K) the compiler checks rather than one checked
// against the Batched object at flush. Make one per object key, at package
// level, and use it for the extent and for everything recorded in it:
//
//	var cronJobStatus = status.Of(CtxCronJob)
//
//	cronJobStatus.Batched(r.API.UpdateStatus, steps...)
//	cronJobStatus.Update(ctx, func(cj *batchv1.CronJob) { ... })
//	cronJobStatus.Pending(ctx).Status.Active
//
// A Handle finds its own extent, not the nearest one: its Batched binds the
// extent under a key only that Handle holds, so a Handle's calls reach the
// extent that will flush its object even inside another object's extent.
// The calls are dropped, and reported, outside the Handle's own Batched,
// including inside a package-level Batched on the same object. Its extent
// is also an ordinary Batched extent, so the package-level Set, Remove,
// Update, Pending and Flush work inside it as before.
type Handle[K Object] struct {
	object typedctx.MustValueContext[K]
	key    *ctxkey.Key[*box]
}

// Of makes the Handle for the object that object resolves. Each call makes
// a distinct Handle with an extent of its own, so share one Handle rather
// than call Of for the same object twice.
func Of[K Object](object typedctx.MustValueContext[K]) Handle[K] {
	return Handle[K]{object: object, key: ctxkey.New[*box]()}
}

// Batched is Batched(object, patchStatus, steps...) for the Handle's object,
// with the extent bound to the Handle. It names no state, as Batched does
// not.
func (h Handle[K]) Batched(patchStatus func(context.Context, K) error, steps ...state.NewStep) state.NewStep {
	return batched(h.object, patchStatus, h.key, steps...)
}

// Flush is Flush(object, patchStatus) for the Handle's extent. The state is
// named Flush, as Flush's is.
func (h Handle[K]) Flush(patchStatus func(context.Context, K) error) state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		return flushIn(ctx, next, h.key, h.object, patchStatus, "status.Handle.Flush")
	})
}

// Update records mutate, applied to the object at flush in call order with
// the extent's other mutations. Only the Handle's own Batched flushes the
// Handle's extent, so the object is always a K.
func (h Handle[K]) Update(ctx context.Context, mutate func(K)) {
	recordIn(ctx, h.key, func(o Object) { mutate(o.(K)) }, "status.Handle.Update")
}

// Wrote records that a step wrote the Handle's object itself and that the
// write returned resourceVersion, so the Handle's next status write uses it
// as its precondition. See Wrote.
func (h Handle[K]) Wrote(ctx context.Context, resourceVersion string) {
	wroteIn(ctx, h.key, resourceVersion, "status.Handle.Wrote")
}

// Pending is the object with every mutation recorded so far in the Handle's
// extent applied. See Pending.
func (h Handle[K]) Pending(ctx context.Context) K {
	return pendingIn(ctx, h.key, h.object, "status.Handle.Pending")
}

// Set records cond for the flush, as Set does. A K without status
// conditions is reported at flush and the condition dropped: a method
// cannot constrain K further than the Handle does.
func (h Handle[K]) Set(ctx context.Context, cond metav1.Condition) {
	what := fmt.Sprintf("status.Handle.Set(%q)", cond.Type)
	recordIn(ctx, h.key, withConditions(what, func(o HasStatusConditions) { o.SetStatusCondition(cond) }), what)
}

// Remove records that conditionType is removed at flush, as Remove does.
func (h Handle[K]) Remove(ctx context.Context, conditionType string) {
	what := fmt.Sprintf("status.Handle.Remove(%q)", conditionType)
	recordIn(ctx, h.key, withConditions(what, func(o HasStatusConditions) { o.RemoveStatusCondition(conditionType) }), what)
}
