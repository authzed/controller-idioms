package component

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/hash"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// Managed builds a reconciliation pipeline around a resource.Resource: List,
// apply, and delete are all derived from Resource, so a Managed only needs
// to say what to build and how to find what it already owns.
//
// Build one with NewManaged, then set optional behaviour with its With and On
// methods. Each method changes the Managed in place and returns it, as
// Kubernetes apply configurations do:
//
//	settings := component.NewManaged(configMaps, ownerKey, hashKey, build).
//	    WithSelector(selector).
//	    WithCurrent(currentKey)
//
// Set every option before building steps from the Managed (Load, Ensure,
// Discard, Teardown) or handing it to other code that builds steps from it.
// The steps read the Managed on every pass, so changing it once they run is
// not safe.
//
// A's type parameter is constrained by resource.Adoptable[A] rather than the
// bare Annotator[A], because a Managed is built over a
// *resource.Resource[K, A], and resource.Resource itself requires
// resource.Adoptable[A] (Annotator plus Labeler). Adoptable embeds Annotator,
// so a type that already implements Annotator only needs to add a WithLabels
// method to satisfy it.
type Managed[K KubeObject, A resource.Adoptable[A]] struct {
	resource          *resource.Resource[K, A]
	owner             typedctx.MustValueContext[types.NamespacedName]
	hashKey           string
	build             func(context.Context) (A, error)
	selector          func(context.Context) labels.Selector
	hasher            hash.ObjectHasher
	current           ctxkey.ContextSet[K]
	onApplied         state.NewStep
	onMultipleMatches state.NewStep
	onApplyError      func(ctx context.Context, err error)
	deleteOptions     []resource.DeleteOption
}

// NewManaged returns a Managed over res for the owner that owner reads from
// the context. It panics if res, owner or build is nil, or hashKey is empty.
//
// res supplies the owner reverse-index, apply, and delete operations Load and
// Ensure use, plus the Conventions (field manager, managed label) that back
// their defaults. Owned objects are found via res.OwnerIndex() keyed by the
// owner's String(), so res.Cache() must have been built with
// informers.WithIndex(res.OwnerIndex()).
//
// owner supplies the namespaced name of the object on whose behalf Load and
// Ensure operate. ctxkey.Key, typedctx.Key and typedctx.DefaultingKey all
// satisfy it.
//
// hashKey is the annotation key Ensure stores the built object's hash under,
// and the key Load and Ensure both compare when partitioning owned objects
// into matching and extra.
//
// build constructs the desired apply configuration for this pass. Ensure adds
// only the hashKey annotation, so build puts on the Conventions' managed
// labels and the owner annotation; without them List never finds what Ensure
// applied, and every pass applies again.
//
// A build, apply or delete error stops the pipeline immediately. A Kubernetes
// API status error routes through RequeueAPIErr, which never marks the key
// done: it requeues after the server's suggested delay, else rate-limited.
// Any other error routes through RequeueErr.
func NewManaged[K KubeObject, A resource.Adoptable[A]](
	res *resource.Resource[K, A],
	owner typedctx.MustValueContext[types.NamespacedName],
	hashKey string,
	build func(context.Context) (A, error),
) *Managed[K, A] {
	switch {
	case res == nil:
		panic("component.NewManaged: nil Resource")
	case owner == nil:
		panic("component.NewManaged: nil owner")
	case hashKey == "":
		panic("component.NewManaged: empty hashKey")
	case build == nil:
		panic("component.NewManaged: nil build")
	}
	return &Managed[K, A]{resource: res, owner: owner, hashKey: hashKey, build: build}
}

// WithSelector sets the selector that filters the owner-indexed objects Load
// and Ensure consider "owned", on top of the owner index itself. Without one,
// the default selector matches any object carrying
// Resource().Conventions().ManagedLabel, with any value.
//
// When one owner has more than one Managed over the same Resource, give each
// its own selector (for example on a component label that its build also
// sets). Otherwise each Managed lists the others' objects as its own, and
// Ensure deletes them because their hash does not match.
func (m *Managed[K, A]) WithSelector(selector func(context.Context) labels.Selector) *Managed[K, A] {
	m.selector = selector
	return m
}

// WithHasher sets the hasher that hashes the built object and compares hash
// annotations for equality. Without one, hash.NewObjectHash() is used.
func (m *Managed[K, A]) WithHasher(hasher hash.ObjectHasher) *Managed[K, A] {
	m.hasher = hasher
	return m
}

// WithCurrent sets the key that receives the single owned object that matches
// the built object's hash, before Ensure continues. It is left unset when zero
// or several objects match.
func (m *Managed[K, A]) WithCurrent(current ctxkey.ContextSet[K]) *Managed[K, A] {
	m.current = current
	return m
}

// OnApplied sets a step that runs in front of the rest of the pipeline after
// a successful apply. A terminal hook ends the pass; a continuing hook
// resumes the pipeline.
func (m *Managed[K, A]) OnApplied(hook state.NewStep) *Managed[K, A] {
	m.onApplied = hook
	return m
}

// OnMultipleMatches sets a step that runs in front of the rest of the
// pipeline when more than one owned object matches. No apply or delete is
// issued.
func (m *Managed[K, A]) OnMultipleMatches(hook state.NewStep) *Managed[K, A] {
	m.onMultipleMatches = hook
	return m
}

// OnApplyError replaces the default routing of an apply error. hook must
// leave exactly one queue operation; Ensure stops afterwards.
func (m *Managed[K, A]) OnApplyError(hook func(ctx context.Context, err error)) *Managed[K, A] {
	m.onApplyError = hook
	return m
}

// WithDeleteOptions sets the options passed to every Resource.Delete that
// Ensure, Discard and Teardown issue: for example resource.WithPropagation,
// for kinds whose dependents must not be orphaned.
func (m *Managed[K, A]) WithDeleteOptions(opts ...resource.DeleteOption) *Managed[K, A] {
	m.deleteOptions = opts
	return m
}

// Resource returns the Resource m was built over.
func (m *Managed[K, A]) Resource() *resource.Resource[K, A] { return m.resource }

// OwnerKey returns the key m reads its owner from.
func (m *Managed[K, A]) OwnerKey() typedctx.MustValueContext[types.NamespacedName] { return m.owner }

// HashKey returns the annotation key m stores the built object's hash under.
func (m *Managed[K, A]) HashKey() string { return m.hashKey }

// apiStatusError is an error carrying a Kubernetes API status. errors.AsType
// needs an error type, which apierrors.APIStatus alone is not.
type apiStatusError interface {
	error
	apierrors.APIStatus
}

// requeueErr uses RequeueAPIErr for API status errors, RequeueErr otherwise.
func requeueErr(ctx context.Context, ops queue.OperationsContext, err error) {
	if _, ok := errors.AsType[apiStatusError](err); ok {
		ops.RequeueAPIErr(ctx, err)
	} else {
		ops.RequeueErr(ctx, err)
	}
}

// named makes step a state named for verb and the managed resource, so each
// Managed's steps are told apart on a chart.
func (m *Managed[K, A]) named(verb string, step state.NewStep) state.NewStep {
	return state.Named(verb+" "+m.resource.GVR().Resource, step)
}

// hookThen continues the pipeline through hook (when set) in front of next.
func hookThen(ctx context.Context, hook state.NewStep, next state.Step) state.Step {
	if hook == nil {
		return state.Continue(ctx, next)
	}
	return state.Continue(ctx, hook(next))
}

// Selector returns the selector List filters the owner-indexed objects with:
// the one set by WithSelector, otherwise the default described there.
func (m *Managed[K, A]) Selector(ctx context.Context) labels.Selector {
	if m.selector != nil {
		return m.selector(ctx)
	}
	conv := m.resource.Conventions()
	req, err := labels.NewRequirement(conv.ManagedLabel, selection.Exists, nil)
	if err != nil {
		utilruntime.HandleError(err)
		return labels.Nothing()
	}
	return labels.NewSelector().Add(*req)
}

// Build runs the build function m was constructed with.
func (m *Managed[K, A]) Build(ctx context.Context) (A, error) { return m.build(ctx) }

// CurrentKey returns the key set by WithCurrent, or nil.
func (m *Managed[K, A]) CurrentKey() ctxkey.ContextSet[K] { return m.current }

// hasherFor returns the hasher set by WithHasher, otherwise
// hash.NewObjectHash().
func (m *Managed[K, A]) hasherFor() hash.ObjectHasher {
	if m.hasher != nil {
		return m.hasher
	}
	return hash.NewObjectHash()
}

// List returns the objects Resource().OwnerIndex() ties to the owner and that
// match Selector. Like Component.List, it skips any indexed object
// with a nil label set outright, before the selector is even consulted.
// An index error (for example, a Cache built without
// Resource().OwnerIndex() installed) is returned to the caller rather than
// swallowed, so Ensure, Load, and Teardown can requeue instead of
// silently treating a broken index as "no owned objects".
func (m *Managed[K, A]) List(ctx context.Context) ([]K, error) {
	owner := m.owner.MustValue(ctx)
	objects, err := m.resource.ByOwnerIndex(owner.String())
	if err != nil {
		return nil, err
	}

	selector := m.Selector(ctx)
	out := make([]K, 0, len(objects))
	for _, o := range objects {
		ls := o.GetLabels()
		if ls == nil {
			continue
		}
		if selector.Matches(labels.Set(ls)) {
			out = append(out, o)
		}
	}
	return out, nil
}

// namedPatch is satisfied by every client-go v0.35+ generated apply
// configuration type: kubernetes/kubernetes#113773 added promoted
// GetName and GetNamespace getters to applyconfiguration-gen's output.
// objectName tries this assertion first and only falls back to marshalling for
// types that predate those getters or report no name.
type namedPatch interface {
	GetName() *string
	GetNamespace() *string
}

// objectName extracts the namespaced name apply configuration patch
// carries. It first tries the namedPatch getters (see its doc). A nil or
// empty name is treated as "no name" and falls through to marshalling
// patch to unstructured via runtime.DefaultUnstructuredConverter -- the
// same conversion Resource.Apply itself performs -- and reading
// metadata.name/metadata.namespace off the result. Apply configurations
// embed an ObjectMetaApplyConfiguration under the "metadata" json tag, so
// the fallback works for any A built the ordinary way (e.g.
// applycorev1.Service(name, namespace). ...). A nil namespace getter reads
// as "", valid for a cluster-scoped object.
func objectName[A any](patch A) (types.NamespacedName, error) {
	if np, ok := any(patch).(namedPatch); ok {
		if name := np.GetName(); name != nil && *name != "" {
			var namespace string
			if ns := np.GetNamespace(); ns != nil {
				namespace = *ns
			}
			return types.NamespacedName{Namespace: namespace, Name: *name}, nil
		}
	}

	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(patch)
	if err != nil {
		return types.NamespacedName{}, err
	}
	u := unstructured.Unstructured{Object: obj}
	return types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()}, nil
}

// Load lists the objects Resource().OwnerIndex() ties to the owner (see List)
// and sets them into into, then continues the pipeline. It performs the same
// listing Ensure does, without building or reconciling anything -- use it
// when a later step needs to read the owned set without also ensuring it.
// ctxkey.Key satisfies into natively; adapt typedctx keys with
// typedctx.AsCtxKey.
//
// A list error (see List) requeues via RequeueErr and stops the pipeline
// immediately, without setting into.
func (m *Managed[K, A]) Load(into ctxkey.ContextSet[[]K]) state.NewStep {
	return m.named("Load", state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		ops := queue.NewQueueOperationsCtx()

		owned, err := m.List(ctx)
		if err != nil {
			ops.RequeueErr(ctx, err)
			return nil
		}

		return state.Continue(into.Set(ctx, owned), next)
	}))
}

// Ensure lists the objects owned by the owner (see List), builds the desired
// object via build, and reconciles the owned set toward it.
//
//	state.Sequence(
//	    managed.Ensure(),
//	    // ... rest of the pipeline runs once the component is reconciled
//	)
//
// A list error (see List) or a build error stops the pipeline immediately
// (see NewManaged for build's error routing). Otherwise, the
// built object is hashed with the hasher (see WithHasher) and annotated with
// the result under HashKey. The owned set is then partitioned by the
// hasher's Equal against each
// object's HashKey annotation (nil-safe: a missing annotation reads as "",
// which only equals a hash of ""). Each owned object is classified exactly
// once, as either matching or extra.
//
//   - Zero matching objects: the built object is applied via Resource.Apply,
//     using Resource.Conventions().FieldManager and force=true. The
//     namespaced name passed to Apply is read off the built object itself
//     (see objectName) rather than threaded in separately, since an apply
//     configuration already names its target. An error deriving that name
//     requeues via RequeueErr and stops. An Apply error is routed as
//     NewManaged describes, unless OnApplyError is set, and stops.
//   - Exactly one matching object: every other owned object is deleted via
//     Resource.Delete. NotFound means the object is already gone and is not
//     an error. Any other error is routed as NewManaged describes and stops.
//   - More than one matching object: neither apply nor delete runs; extras
//     are only pruned when there's a single matching object.
//
// On every non-erroring path, Ensure continues the pipeline, letting the
// composing pipeline decide what (if anything) runs next. The optional hooks
// on Managed (WithCurrent, OnApplied, OnMultipleMatches, OnApplyError)
// adjust the paths above; with all unset, behavior is as described.
func (m *Managed[K, A]) Ensure() state.NewStep {
	return m.named("Ensure", state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		ops := queue.NewQueueOperationsCtx()

		owned, err := m.List(ctx)
		if err != nil {
			ops.RequeueErr(ctx, err)
			return nil
		}

		built, err := m.build(ctx)
		if err != nil {
			requeueErr(ctx, ops, err)
			return nil
		}

		hasher := m.hasherFor()
		objHash := hasher.Hash(built)
		built = built.WithAnnotations(map[string]string{m.hashKey: objHash})

		matching := make([]K, 0, len(owned))
		extra := make([]K, 0, len(owned))
		for _, o := range owned {
			if hasher.Equal(o.GetAnnotations()[m.hashKey], objHash) {
				matching = append(matching, o)
			} else {
				extra = append(extra, o)
			}
		}

		if len(matching) == 0 {
			nn, err := objectName(built)
			if err != nil {
				ops.RequeueErr(ctx, err)
				return nil
			}
			if _, err := m.resource.Apply(ctx, nn, built, m.resource.Conventions().FieldManager, true); err != nil {
				if m.onApplyError != nil {
					m.onApplyError(ctx, err)
				} else {
					requeueErr(ctx, ops, err)
				}
				return nil
			}
			return hookThen(ctx, m.onApplied, next)
		}

		if len(matching) == 1 {
			if m.current != nil {
				ctx = m.current.Set(ctx, matching[0])
			}
			for _, o := range extra {
				nn := types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}
				if err := m.resource.Delete(ctx, nn, m.deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
					requeueErr(ctx, ops, err)
					return nil
				}
			}
			return state.Continue(ctx, next)
		}

		return hookThen(ctx, m.onMultipleMatches, next)
	}))
}

// Discard deletes every owned object (see List) and continues the pipeline.
// A NotFound delete error is ignored; any other delete error is reported via
// utilruntime.HandleError and the remaining objects are still deleted. A List
// error requeues via RequeueErr and stops.
func (m *Managed[K, A]) Discard() state.NewStep {
	return m.named("Discard", state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		ops := queue.NewQueueOperationsCtx()

		owned, err := m.List(ctx)
		if err != nil {
			ops.RequeueErr(ctx, err)
			return nil
		}

		for _, o := range owned {
			nn := types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}
			if err := m.resource.Delete(ctx, nn, m.deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
				utilruntime.HandleError(err)
			}
		}

		return state.Continue(ctx, next)
	}))
}

// Teardown is the state-pipeline counterpart to Ensure for the deletion
// path: it lists the objects owned by the owner (see List, the same listing
// Ensure and Load use) and issues Resource.Delete for each. It's meant to
// run on the owner's deletion path ahead of the step that removes its
// finalizer, so the finalizer isn't removed until every object this Managed
// created is gone:
//
//	// cleanup is a *finalizer.Finalizer; Remove runs only once
//	// Teardown finds nothing left.
//	finalizer.Finalize(ctxObject, cleanup.Remove,
//	    managed.Teardown(),
//	)
//
// A list error (see List) requeues via RequeueErr and stops immediately --
// this matters in particular for a Cache built without
// Resource.OwnerIndex() installed, which must not be mistaken for "nothing
// owned" and allowed to fall through to finalizer removal.
//
// Zero owned objects: Teardown continues the pipeline -- GC is complete,
// and whatever runs next (ordinarily the step that removes the finalizer)
// may proceed.
//
// One or more owned objects: Resource.Delete is issued for each. A NotFound
// error is tolerated. List reads the owner-indexed informer cache (see
// List), which routinely lags the API server's own state. An object this
// or a prior pass already deleted server-side can still show up here and
// get a delete re-attempted that has nothing left to do. Teardown treats
// that as already-gone and moves on to the next owned object. Any other
// error is routed as NewManaged describes (RequeueAPIErr for an API status
// error, RequeueErr otherwise) and stops immediately, leaving any deletes
// already issued in effect.
//
// Otherwise, once every delete has been issued (or tolerated as
// already-gone), Teardown requeues via Requeue and stops. Requeue is
// rate-limited, so while deletes are still pending the re-checks back off
// exponentially. It never continues the pipeline in the same pass it issued
// deletes, since the objects it just asked the API server to delete are not
// necessarily gone yet. The next reconcile's list observes fewer owned
// objects, and Teardown only continues once that list comes back empty.
func (m *Managed[K, A]) Teardown() state.NewStep {
	return m.named("Teardown", state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		ops := queue.NewQueueOperationsCtx()

		owned, err := m.List(ctx)
		if err != nil {
			ops.RequeueErr(ctx, err)
			return nil
		}
		if len(owned) == 0 {
			return state.Continue(ctx, next)
		}

		for _, o := range owned {
			nn := types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}
			if err := m.resource.Delete(ctx, nn, m.deleteOptions...); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				requeueErr(ctx, ops, err)
				return nil
			}
		}

		ops.Requeue(ctx)
		return nil
	}))
}
