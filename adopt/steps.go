package adopt

import (
	"context"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// Config bundles the context accessors, the Resource, and the optional hooks
// that Visible, Own, Prune, and Adopt use to adopt a single adoptee object
// on behalf of a single owner. Build one with New, set optional behaviour
// with its With and On methods, and pass it to Visible, Own, and Prune (or
// just to Adopt, which composes all three):
//
//	creds := adopt.New(secrets, ownerKey, secretRef, credentials).
//	    OnMissing(requeueLater)
//	state.Sequence(adopt.Adopt(creds), next)
//
// Each method changes the Config in place and returns it, as Kubernetes
// apply configurations do. Set every option before building steps from the
// Config (Visible, Own, Prune, Adopt). The steps read the Config on every
// pass, so changing it once they run is not safe.
//
// Resource().Cache() must have been built with
// informers.WithIndex(Resource().OwnerIndex()) — Own and Prune query that
// index via Resource.ByOwnerIndex, and requeue with an error (see Own, Prune)
// if it was never installed.
type Config[K Object, A Adoptable[A]] struct {
	resource         *resource.Resource[K, A]
	owner            typedctx.MustValueContext[types.NamespacedName]
	adoptee          typedctx.MustValueContext[types.NamespacedName]
	adopted          ctxkey.ContextSet[K]
	objectAdopted    func(ctx context.Context, obj K)
	objectMissing    func(ctx context.Context, err error)
	extraLabels      func(owner types.NamespacedName) map[string]string
	otherOwnerPrefix string
}

// New returns a Config that adopts the object adoptee names on behalf of the
// object owner names, over res. It panics if any argument is nil.
//
// res supplies the conventions (managed label, owner annotation shape, field
// managers) and the apply/exists/cache/index operations used to adopt. See
// the Config doc comment for the index requirement on res.Cache().
//
// owner supplies the namespaced name of the object on whose behalf adoption
// is performed; its per-owner annotation key and field manager are derived
// from it via res.Conventions().
//
// adoptee supplies the namespaced name of the object to adopt. An empty Name
// runs Visible and Own in cleanup-only mode — nothing new is labelled or
// annotated — while Prune still removes the owner's stale annotations from
// any previously-owned object.
//
// adopted receives the adopted (or already-owned) object once Own completes.
// ctxkey.Key satisfies it natively; adapt typedctx keys with
// typedctx.AsCtxKey.
func New[K Object, A Adoptable[A]](
	res *resource.Resource[K, A],
	owner, adoptee typedctx.MustValueContext[types.NamespacedName],
	adopted ctxkey.ContextSet[K],
) *Config[K, A] {
	switch {
	case res == nil:
		panic("adopt.New: nil Resource")
	case owner == nil:
		panic("adopt.New: nil owner")
	case adoptee == nil:
		panic("adopt.New: nil adoptee")
	case adopted == nil:
		panic("adopt.New: nil adopted")
	}
	return &Config[K, A]{resource: res, owner: owner, adoptee: adoptee, adopted: adopted}
}

// OnAdopted sets a func that Own calls after it successfully annotates a
// newly-adopted object.
func (cfg *Config[K, A]) OnAdopted(hook func(ctx context.Context, obj K)) *Config[K, A] {
	cfg.objectAdopted = hook
	return cfg
}

// OnMissing sets a func that Visible calls when the adoptee cannot be found —
// neither in the cache nor by a live check. If hook performs a queue
// operation (e.g. RequeueErr), that operation ends the pipeline and Visible
// adds none of its own.
func (cfg *Config[K, A]) OnMissing(hook func(ctx context.Context, err error)) *Config[K, A] {
	cfg.objectMissing = hook
	return cfg
}

// WithExtraLabels sets a func returning labels Visible applies for the owner
// together with Resource().Conventions().ManagedLabels(): for example a
// component label an owner index filters on. Visible treats a cached object
// lacking any of them as not yet visible. Prune's label removal removes them
// along with the managed labels.
func (cfg *Config[K, A]) WithExtraLabels(labels func(owner types.NamespacedName) map[string]string) *Config[K, A] {
	cfg.extraLabels = labels
	return cfg
}

// WithOtherOwnerPrefix sets the annotation prefix Prune reads as another
// owner's claim, in place of the Conventions' OwnerAnnotationPrefix. Set it
// to a broader prefix when several adoptions share the managed labels but
// write their claims under different prefixes, so pruning one claim keeps the
// labels another still needs.
func (cfg *Config[K, A]) WithOtherOwnerPrefix(prefix string) *Config[K, A] {
	cfg.otherOwnerPrefix = prefix
	return cfg
}

// Resource returns the Resource cfg was built over.
func (cfg *Config[K, A]) Resource() *resource.Resource[K, A] { return cfg.resource }

// visibleLabels returns the labels Visible applies for owner.
func (cfg *Config[K, A]) visibleLabels(owner types.NamespacedName) map[string]string {
	labels := cfg.resource.Conventions().ManagedLabels()
	if cfg.extraLabels != nil {
		for k, v := range cfg.extraLabels(owner) {
			labels[k] = v
		}
	}
	return labels
}

// visibleOptions holds the options collected from a Visible (or Adopt)
// call's VisibleOption arguments.
type visibleOptions struct {
	continueIfMissing bool
}

// VisibleOption configures Visible, and — through its opts parameter —
// Adopt.
type VisibleOption func(*visibleOptions)

// ContinueIfMissing changes Visible's behavior when the adoptee cannot be
// found. Instead of terminating the pipeline after calling the
// Config.OnMissing hook, Visible continues to the next step (unless
// that hook performed a queue operation, which still ends it). It also marks
// the pipeline so that any Own and Prune steps that follow (directly, or
// via Adopt) become no-ops for the rest of this pipeline run.
//
// This lets a controller keep processing downstream steps — for example,
// to surface a status condition — even when the object it would otherwise
// adopt isn't there yet. Own and Prune won't act on stale index state.
//
// The marker this sets is scoped to a single adoption. Every call to
// Visible re-scopes it at entry, so a pipeline that composes more than one
// Adopt (for example via state.Sequence) can't have one Adopt's
// ContinueIfMissing suppress a later Adopt's Own and Prune.
func ContinueIfMissing() VisibleOption {
	return func(o *visibleOptions) {
		o.continueIfMissing = true
	}
}

// skipKey marks a context as having taken Visible's ContinueIfMissing
// missing-path, so Own and Prune know to pass through unchanged instead of
// acting on an adoptee that was never confirmed to exist. It is
// package-internal: the only way to set it is by returning through
// Visible, and the only way to observe it is from Own and Prune.
//
// Its scope is a single adoption. Visible resets it to false at the start
// of every call, before evaluating its own paths, so it only ever reflects
// the most recently entered Visible. This keeps one Adopt's
// ContinueIfMissing from leaking into a later Adopt composed after it in
// the same pipeline — without the reset, a missing adoptee in one Adopt
// would also suppress the next Adopt's Own and Prune.
var skipKey = ctxkey.NewWithDefault[bool](false)

// Visible ensures the adoptee (see New) carries the controller's managed
// label, so it becomes visible through a label-filtered watch.
//
// If the adoptee's Name is empty, Visible continues immediately. This runs
// the rest of the recipe in cleanup-only mode: nothing new is labelled,
// but Prune still removes stale ownership from previously-adopted
// objects.
//
// Otherwise: a cache hit (via Resource.GetFromCache) carrying every label in
// Resource.Conventions().ManagedLabels() continues immediately, since the
// object is already visible. A cache hit lacking any of them is labelled as
// described under "present" below. A cache miss falls back to a live
// Resource.Exists check:
//
//   - missing: the Config.OnMissing hook is called, if set. If it performed
//     a queue operation, that operation ends the pipeline. Otherwise the
//     pipeline terminates via queue.NewQueueOperationsCtx().Done — the
//     outcome-recorded way to signal that there's nothing more to do this
//     pass. Passing ContinueIfMissing instead continues the pipeline past
//     adoption, with Own and Prune becoming no-ops for the rest of this
//     pipeline run.
//   - present: Resource.Apply labels the adoptee with
//     Resource.Conventions().ManagedLabels() and Config.WithExtraLabels, using
//     Resource.Conventions().FieldManager as the field manager, force=true.
//     An API error requeues via RequeueAPIErr and terminates.
//
// Every call to Visible re-scopes the internal ContinueIfMissing marker to
// false before evaluating any of the paths above, so composing more than
// one Adopt in a pipeline is safe: only the missing-path of *this* call can
// set it back to true, and only for the Own and Prune that follow until the
// next Visible.
func Visible[K Object, A Adoptable[A]](cfg *Config[K, A], opts ...VisibleOption) state.NewStep {
	var o visibleOptions
	for _, opt := range opts {
		opt(&o)
	}

	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		ops := queue.NewQueueOperationsCtx()
		ctx = skipKey.Set(ctx, false)
		adoptee := cfg.adoptee.MustValue(ctx)

		if adoptee.Name == "" {
			return state.Continue(ctx, next)
		}

		conv := cfg.resource.Conventions()
		labels := cfg.visibleLabels(cfg.owner.MustValue(ctx))
		cached, hit := cfg.resource.GetFromCache(adoptee)
		if hit && hasLabels(cached.GetLabels(), labels) {
			return state.Continue(ctx, next)
		}

		// A cached object may already be gone live. Applies to one carry its
		// cached UID (see withUID), so a stale cache yields Conflict here
		// rather than a recreated, label-only object.
		missing := func(err error) state.Step {
			if cfg.objectMissing != nil && missingHookTerminated(ctx, ops, cfg.objectMissing, err) {
				return nil
			}
			if o.continueIfMissing {
				return state.Continue(skipKey.Set(ctx, true), next)
			}
			ops.Done(ctx)
			return nil
		}

		if !hit {
			if err := cfg.resource.Exists(ctx, adoptee); err != nil {
				return missing(err)
			}
		}

		patch := cfg.resource.NewPatch(adoptee).WithLabels(labels)
		if hit {
			patch = withUID(patch, cached.GetUID())
		}
		if _, err := cfg.resource.Apply(ctx, adoptee, patch, conv.FieldManager, true); err != nil {
			if hit && cached.GetUID() != "" && apierrors.IsConflict(err) {
				return missing(err)
			}
			ops.RequeueAPIErr(ctx, err)
			return nil
		}

		return state.Continue(ctx, next)
	})
}

// withUID sets uid on patch when patch supports it (client-go apply
// configurations do) and uid is non-empty. A UID in a server-side apply is a
// precondition: if the object is gone, the API server answers 409 Conflict
// instead of creating a new object; if it was replaced (same name, new UID),
// the apply fails with 422 Invalid (immutable metadata.uid). Use it for applies
// that target an object read from the informer cache, which may be stale.
func withUID[A any](patch A, uid types.UID) A {
	if uid == "" {
		return patch
	}
	if u, ok := any(patch).(interface{ WithUID(types.UID) A }); ok {
		return u.WithUID(uid)
	}
	return patch
}

// missingHookTerminated calls hook and reports whether it performed a queue
// operation through ops, in which case that operation ends the pipeline.
func missingHookTerminated(ctx context.Context, ops queue.OperationsContext, hook func(context.Context, error), err error) bool {
	q, ok := ops.Value(ctx)
	if !ok {
		hook(ctx, err)
		return false
	}
	tracked := &terminationTracker{Interface: q}
	hook(ops.WithValue(ctx, tracked), err)
	return tracked.terminated
}

// terminationTracker records whether any terminal queue operation was called.
type terminationTracker struct {
	queue.Interface
	terminated bool
}

func (t *terminationTracker) Done() {
	t.terminated = true
	t.Interface.Done()
}

func (t *terminationTracker) RequeueAfter(d time.Duration) {
	t.terminated = true
	t.Interface.RequeueAfter(d)
}

func (t *terminationTracker) Requeue() {
	t.terminated = true
	t.Interface.Requeue()
}

func (t *terminationTracker) RequeueErr(err error) {
	t.terminated = true
	t.Interface.RequeueErr(err)
}

func (t *terminationTracker) RequeueAPIErr(err error) {
	t.terminated = true
	t.Interface.RequeueAPIErr(err)
}

// hasLabels reports whether have contains every key/value pair in want.
func hasLabels(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// ownedPrologueResult holds the values Own and Prune both need before
// acting: the owner's and the adoptee's namespaced names, Resource's
// Conventions, and the objects Resource.ByOwnerIndex ties to the owner.
type ownedPrologueResult[K Object] struct {
	owner   types.NamespacedName
	adoptee types.NamespacedName
	conv    resource.Conventions
	objects []K
}

// ownedPrologue resolves the ownedPrologueResult shared by Own and Prune,
// and reports whether the caller should proceed. proceed is false in two
// cases. If cfg's pipeline took Visible's ContinueIfMissing missing-path,
// out is the pass-through state.Continue for next. If
// Config.Resource().ByOwnerIndex errors, out is nil after requeuing via
// RequeueErr. Callers should return out directly whenever proceed is false.
func ownedPrologue[K Object, A Adoptable[A]](ctx context.Context, cfg *Config[K, A], next state.Step) (result ownedPrologueResult[K], proceed bool, out state.Step) {
	if skipKey.Value(ctx) {
		return ownedPrologueResult[K]{}, false, state.Continue(ctx, next)
	}

	ops := queue.NewQueueOperationsCtx()
	result.owner = cfg.owner.MustValue(ctx)
	result.adoptee = cfg.adoptee.MustValue(ctx)
	result.conv = cfg.resource.Conventions()

	var err error
	result.objects, err = cfg.resource.ByOwnerIndex(result.owner.String())
	if err != nil {
		ops.RequeueErr(ctx, err)
		return ownedPrologueResult[K]{}, false, nil
	}

	return result, true, nil
}

// Own ensures the adoptee carries an owner-specific annotation for the owner
// (see New for owner, adoptee and adopted).
//
// It queries Config.Resource().ByOwnerIndex for the owner's String() — see
// the Config doc comment for the index requirement this places on
// Resource.Cache(). If one of the indexed objects has the same namespaced
// name as the adoptee and carries the owner's annotation with the value
// Owned, it is already owned: Own sets the adopted key to it and continues.
//
// Otherwise, if the adoptee has a non-empty Name, Own applies an
// owner-scoped annotation (Resource.Conventions().OwnerAnnotationKey(owner)
// mapped to Owned) using Resource.Conventions().OwnerFieldManager(owner) as
// the field manager (force=true), so that server-side apply can reconcile
// each owner's annotation independently of any others. On success, the
// Config.OnAdopted hook is called, if set, and the adopted key is set to the
// result. If the adoptee's Name is empty and no match was found, the adopted
// key is set to K's zero value instead: Own always sets the adopted key.
//
// An index error requeues via RequeueErr and terminates; an apply (API)
// error requeues via RequeueAPIErr and terminates.
//
// A pipeline that took Visible's ContinueIfMissing missing-path passes
// through Own unchanged.
func Own[K Object, A Adoptable[A]](cfg *Config[K, A]) state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		p, proceed, out := ownedPrologue(ctx, cfg, next)
		if !proceed {
			return out
		}
		ops := queue.NewQueueOperationsCtx()

		// The adoptee is claimed when it carries the owner's annotation, not merely
		// when the index lists it: a caller's index (Resource.WithOwnerIndex)
		// may also key on a label, which Visible has just applied.
		ownerAnnotationKey := p.conv.OwnerAnnotationKey(p.owner)
		var matched K
		found := false
		for _, obj := range p.objects {
			if obj.GetName() == p.adoptee.Name && obj.GetNamespace() == p.adoptee.Namespace &&
				obj.GetAnnotations()[ownerAnnotationKey] == Owned {
				matched = obj
				found = true
				break
			}
		}

		if !found && p.adoptee.Name != "" {
			patch := cfg.resource.NewPatch(p.adoptee).WithAnnotations(map[string]string{
				p.conv.OwnerAnnotationKey(p.owner): Owned,
			})
			if cached, hit := cfg.resource.GetFromCache(p.adoptee); hit {
				patch = withUID(patch, cached.GetUID())
			}
			result, err := cfg.resource.Apply(ctx, p.adoptee, patch, p.conv.OwnerFieldManager(p.owner), true)
			if err != nil {
				ops.RequeueAPIErr(ctx, err)
				return nil
			}
			if cfg.objectAdopted != nil {
				cfg.objectAdopted(ctx, result)
			}
			ctx = cfg.adopted.Set(ctx, result)
		} else {
			ctx = cfg.adopted.Set(ctx, matched)
		}

		return state.Continue(ctx, next)
	})
}

// Prune removes the owner's ownership from any indexed object other
// than the adoptee — objects that were previously adopted on the owner's
// behalf but are no longer referenced.
//
// For each object returned by Config.Resource().OwnerIndex() (see Own for the
// index requirement) whose namespaced name is not the adoptee's, Prune
// removes the owner's per-owner annotation with an empty-annotation apply
// using Resource.Conventions().OwnerFieldManager(owner) (force=true). If no other
// owner-prefixed annotation remains on the object afterward, Prune also
// removes the managed labels with an empty-label apply using
// Resource.Conventions().FieldManager (force=true) — leaving the labels in
// place when any other owner still references the object. Only annotations
// whose value is Owned count as ownership: an owner-prefixed annotation
// with any other value is neither removed nor treated as another owner's
// claim when deciding whether the managed labels can go.
//
// An index error requeues via RequeueErr and terminates; an apply (API)
// error requeues via RequeueAPIErr and terminates.
//
// A pipeline that took Visible's ContinueIfMissing missing-path passes
// through Prune unchanged.
func Prune[K Object, A Adoptable[A]](cfg *Config[K, A]) state.NewStep {
	return state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		p, proceed, out := ownedPrologue(ctx, cfg, next)
		if !proceed {
			return out
		}
		ops := queue.NewQueueOperationsCtx()

		ownerAnnotationKey := p.conv.OwnerAnnotationKey(p.owner)
		otherOwnerPrefix := p.conv.OwnerAnnotationPrefix
		if cfg.otherOwnerPrefix != "" {
			otherOwnerPrefix = cfg.otherOwnerPrefix
		}

		for _, old := range p.objects {
			if old.GetName() == p.adoptee.Name && old.GetNamespace() == p.adoptee.Namespace {
				continue
			}

			nn := types.NamespacedName{Namespace: old.GetNamespace(), Name: old.GetName()}
			hasOtherOwner := false
			for k, v := range old.GetAnnotations() {
				// Only the Owned value marks an ownership claim.
				if v != Owned {
					continue
				}
				if k == ownerAnnotationKey {
					patch := withUID(cfg.resource.NewPatch(nn).WithAnnotations(map[string]string{}), old.GetUID())
					if _, err := cfg.resource.Apply(ctx, nn, patch, p.conv.OwnerFieldManager(p.owner), true); err != nil {
						ops.RequeueAPIErr(ctx, err)
						return nil
					}
					continue
				}
				if strings.HasPrefix(k, otherOwnerPrefix) {
					hasOtherOwner = true
				}
			}

			if !hasOtherOwner {
				patch := withUID(cfg.resource.NewPatch(nn).WithLabels(map[string]string{}), old.GetUID())
				if _, err := cfg.resource.Apply(ctx, nn, patch, p.conv.FieldManager, true); err != nil {
					ops.RequeueAPIErr(ctx, err)
					return nil
				}
			}
		}

		return state.Continue(ctx, next)
	})
}

// Adopt composes Visible, Own, and Prune into the full adoption recipe:
// labelling the adoptee visible, then annotating (or recognizing) it as owned
// by the owner, then pruning the owner's stale ownership from any
// other indexed object. opts configures Visible (see ContinueIfMissing).
//
//	state.Sequence(
//	    adopt.Adopt(cfg),
//	    // ... rest of the pipeline runs once the adoptee is visible and owned
//	    // (or, with adopt.ContinueIfMissing(), even if it wasn't found)
//	)
func Adopt[K Object, A Adoptable[A]](cfg *Config[K, A], opts ...VisibleOption) state.NewStep {
	return state.Sequence(Visible(cfg, opts...), Own(cfg), Prune(cfg))
}
