package fake

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"sync/atomic"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgotesting "k8s.io/client-go/testing"
)

// WithAPIServerSemantics gives the client the write bookkeeping of a real
// API server, which the upstream fake lacks:
//
//   - create sets a UID (unless one is given), the creationTimestamp, and
//     generation 1;
//   - seed objects (WithObjects) get the UID, creationTimestamp, generation 1
//     and resourceVersion they lack, and keep the ones they carry;
//   - every stored write gets a new resourceVersion from one counter shared by
//     all resources (decimal, increasing);
//   - an update or patch whose resourceVersion is set and differs from the
//     stored one is a Conflict;
//   - a write to the main resource keeps the stored status, and bumps the
//     generation only when the spec changes (for kinds without a spec, any
//     field outside metadata and status);
//   - a write to the status subresource keeps everything but the status;
//   - a write whose result equals the stored object, ignoring resourceVersion
//     and managedFields times, is a no-op: nothing is stored, no watch event
//     is sent, and the stored object is returned with its resourceVersion;
//   - a Secret's stringData is merged into its data on every write, and is
//     not stored;
//   - a delete of an object with finalizers sets its deletionTimestamp and
//     keeps it; writes keep that timestamp; a write that leaves a deleting
//     object with no finalizers deletes it.
//
// This covers create, update, update status, JSON, merge and strategic merge
// patches, server-side apply, and delete. As without this option, a strategic
// merge patch to a resource registered with WithCRDs or WithCRDBytes is a 415.
// Other subresources are left as the upstream fake has them, as are objects
// written through Tracker().
func WithAPIServerSemantics() ClientOption {
	return func(c *clientConfig) {
		c.apiServer = true
	}
}

// apiServer is the reactor WithAPIServerSemantics puts at the front of the
// reaction chain. It answers writes itself: it computes the object to store,
// then hands it to the reactors that were behind it as a plain create or
// update, so the tracker writes (and notifies) only what changed.
type apiServer struct {
	scheme       *runtime.Scheme
	crdResources map[schema.GroupResource]bool // served by a CRD: no strategic merge patch
	tracker      clientgotesting.ObjectTracker
	fieldManaged clientgotesting.ObjectTracker
	crdApply     *crdApplier
	rest         []clientgotesting.Reactor
	rv, uid      atomic.Int64
}

var _ clientgotesting.Reactor = (*apiServer)(nil)

func (s *apiServer) Handles(clientgotesting.Action) bool { return true }

func (s *apiServer) React(action clientgotesting.Action) (bool, runtime.Object, error) {
	switch a := action.(type) {
	case clientgotesting.CreateActionImpl:
		u, ok := a.GetObject().(*unstructured.Unstructured)
		if !ok || a.GetSubresource() != "" {
			return false, nil, nil
		}
		s.stampCreate(u)
		foldStringData(a.GetResource(), u)
		a.Object = u
		return s.invoke(a)
	case clientgotesting.UpdateActionImpl:
		u, ok := a.GetObject().(*unstructured.Unstructured)
		if !ok || !handledSubresource(a.GetSubresource()) {
			return false, nil, nil
		}
		cur, err := s.stored(a.GetResource(), a.GetNamespace(), u.GetName())
		if err != nil {
			return true, nil, err
		}
		return s.write(a.GetResource(), a.GetNamespace(), a.GetSubresource(), cur, u)
	case clientgotesting.PatchActionImpl:
		if !handledSubresource(a.GetSubresource()) {
			return false, nil, nil
		}
		if a.GetPatchType() == types.ApplyPatchType {
			return s.apply(a)
		}
		if gr := a.GetResource().GroupResource(); a.GetPatchType() == types.StrategicMergePatchType && s.crdResources[gr] {
			return true, nil, unsupportedPatch(a.GetPatchType(), gr.String())
		}
		cur, err := s.stored(a.GetResource(), a.GetNamespace(), a.GetName())
		if err != nil {
			return true, nil, err
		}
		patched, err := s.patch(cur, a)
		if err != nil {
			return true, nil, err
		}
		return s.write(a.GetResource(), a.GetNamespace(), a.GetSubresource(), cur, patched)
	case clientgotesting.DeleteActionImpl:
		if a.GetSubresource() != "" {
			return false, nil, nil
		}
		cur, err := s.stored(a.GetResource(), a.GetNamespace(), a.GetName())
		if err != nil || len(cur.GetFinalizers()) == 0 {
			return false, nil, nil // the upstream fake deletes it, or reports NotFound
		}
		if cur.GetDeletionTimestamp() != nil {
			return true, cur, nil
		}
		marked := cur.DeepCopy()
		now := metav1.Now()
		marked.SetDeletionTimestamp(&now)
		marked.SetDeletionGracePeriodSeconds(new(int64))
		marked.SetResourceVersion(s.nextRV())
		return s.invoke(clientgotesting.NewUpdateAction(a.GetResource(), a.GetNamespace(), marked))
	}
	return false, nil, nil
}

func handledSubresource(sub string) bool { return sub == "" || sub == "status" }

func (s *apiServer) nextRV() string { return strconv.FormatInt(s.rv.Add(1), 10) }

// stampCreate sets the metadata the API server assigns on create.
func (s *apiServer) stampCreate(u *unstructured.Unstructured) {
	if u.GetUID() == "" {
		u.SetUID(types.UID(fmt.Sprintf("00000000-0000-0000-0000-%012d", s.uid.Add(1))))
	}
	u.SetCreationTimestamp(metav1.Now())
	u.SetGeneration(1)
	u.SetResourceVersion(s.nextRV())
}

// stampSeeds sets the create metadata that seed objects lack, keeping what
// they carry. The resourceVersion counter starts above the largest numeric
// seed resourceVersion, so later writes still get increasing ones.
func (s *apiServer) stampSeeds(seeds []*unstructured.Unstructured) {
	for _, u := range seeds {
		if rv, err := strconv.ParseInt(u.GetResourceVersion(), 10, 64); err == nil && rv > s.rv.Load() {
			s.rv.Store(rv)
		}
	}
	for _, u := range seeds {
		if u.GetUID() == "" {
			u.SetUID(types.UID(fmt.Sprintf("00000000-0000-0000-0000-%012d", s.uid.Add(1))))
		}
		if ts := u.GetCreationTimestamp(); ts.IsZero() {
			u.SetCreationTimestamp(metav1.Now())
		}
		if u.GetGeneration() == 0 {
			u.SetGeneration(1)
		}
		if u.GetResourceVersion() == "" {
			u.SetResourceVersion(s.nextRV())
		}
	}
}

func (s *apiServer) stored(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
	obj, err := s.tracker.Get(gvr, ns, name)
	if err != nil {
		return nil, err
	}
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return u, nil
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}

// write stores in as the new state of cur, written to subresource sub, or
// returns cur if that changes nothing.
func (s *apiServer) write(gvr schema.GroupVersionResource, ns, sub string, cur, in *unstructured.Unstructured) (bool, runtime.Object, error) {
	if rv := in.GetResourceVersion(); rv != "" && rv != cur.GetResourceVersion() {
		return true, nil, apierrors.NewConflict(gvr.GroupResource(), cur.GetName(),
			fmt.Errorf("the object has been modified; please apply your changes to the latest version and try again (resourceVersion %s, stored %s)", rv, cur.GetResourceVersion()))
	}
	next := merge(cur, in, sub)
	if sub == "" {
		foldStringData(gvr, next)
	}
	if ts := cur.GetDeletionTimestamp(); ts != nil {
		// Only a delete sets the deletion timestamp, and nothing clears it.
		next.SetDeletionTimestamp(ts)
		next.SetDeletionGracePeriodSeconds(cur.GetDeletionGracePeriodSeconds())
		if len(next.GetFinalizers()) == 0 {
			// The write is stored, so watchers see the object at the
			// resourceVersion the write returns, and then it is deleted.
			next.SetResourceVersion(s.nextRV())
			if _, _, err := s.invoke(clientgotesting.NewUpdateSubresourceAction(gvr, sub, ns, next)); err != nil {
				return true, nil, err
			}
			if _, _, err := s.invoke(clientgotesting.NewDeleteAction(gvr, ns, cur.GetName())); err != nil {
				return true, nil, err
			}
			return true, next, nil
		}
	}
	if sameIgnoringVolatile(cur, next) {
		return true, cur, nil
	}
	next.SetResourceVersion(s.nextRV())
	return s.invoke(clientgotesting.NewUpdateSubresourceAction(gvr, sub, ns, next))
}

// foldStringData merges a core Secret's stringData into its data, as the API
// server does on every write; stringData is never stored.
func foldStringData(gvr schema.GroupVersionResource, u *unstructured.Unstructured) {
	if gvr.Group != "" || gvr.Resource != "secrets" {
		return
	}
	stringData, ok, _ := unstructured.NestedStringMap(u.Object, "stringData")
	if !ok {
		return
	}
	data, _, _ := unstructured.NestedMap(u.Object, "data")
	if data == nil {
		data = map[string]any{}
	}
	for k, v := range stringData {
		data[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	_ = unstructured.SetNestedMap(u.Object, data, "data")
	unstructured.RemoveNestedField(u.Object, "stringData")
}

// merge returns the object a write of in to subresource sub of cur stores.
func merge(cur, in *unstructured.Unstructured, sub string) *unstructured.Unstructured {
	if sub == "status" {
		out := cur.DeepCopy()
		copyField(out, in, "status")
		if _, ok, _ := unstructured.NestedFieldNoCopy(in.Object, "metadata", "managedFields"); ok {
			out.SetManagedFields(in.GetManagedFields())
		}
		return out
	}
	out := in.DeepCopy()
	out.SetUID(cur.GetUID())
	out.SetCreationTimestamp(cur.GetCreationTimestamp())
	out.SetGeneration(cur.GetGeneration())
	if _, ok, _ := unstructured.NestedFieldNoCopy(in.Object, "metadata", "managedFields"); !ok {
		out.SetManagedFields(cur.GetManagedFields())
	}
	copyField(out, cur, "status")
	if specChanged(cur, out) {
		out.SetGeneration(cur.GetGeneration() + 1)
	}
	return out
}

// specChanged reports whether the spec differs between a and b; for kinds
// with no spec, whether any field outside metadata and status does.
func specChanged(a, b *unstructured.Unstructured) bool {
	_, aSpec := a.Object["spec"]
	_, bSpec := b.Object["spec"]
	if aSpec || bSpec {
		return !equality.Semantic.DeepEqual(a.Object["spec"], b.Object["spec"])
	}
	skip := map[string]bool{"metadata": true, "status": true, "apiVersion": true, "kind": true}
	strip := func(u *unstructured.Unstructured) map[string]any {
		m := make(map[string]any, len(u.Object))
		for k, v := range u.Object {
			if !skip[k] {
				m[k] = v
			}
		}
		return m
	}
	return !equality.Semantic.DeepEqual(strip(a), strip(b))
}

// sameIgnoringVolatile reports whether a and b are equal apart from
// resourceVersion and the times in managedFields.
func sameIgnoringVolatile(a, b *unstructured.Unstructured) bool {
	norm := func(u *unstructured.Unstructured) map[string]any {
		u = u.DeepCopy()
		u.SetResourceVersion("")
		mf, ok, _ := unstructured.NestedSlice(u.Object, "metadata", "managedFields")
		if ok {
			for _, e := range mf {
				if m, ok := e.(map[string]any); ok {
					delete(m, "time")
				}
			}
			_ = unstructured.SetNestedSlice(u.Object, mf, "metadata", "managedFields")
		}
		return u.Object
	}
	return equality.Semantic.DeepEqual(norm(a), norm(b))
}

func copyField(dst, src *unstructured.Unstructured, field string) {
	if v, ok := src.Object[field]; ok {
		dst.Object[field] = runtime.DeepCopyJSONValue(v)
	} else {
		delete(dst.Object, field)
	}
}

// patch applies a JSON, merge or strategic merge patch to a copy of cur.
func (s *apiServer) patch(cur *unstructured.Unstructured, a clientgotesting.PatchActionImpl) (*unstructured.Unstructured, error) {
	orig, err := cur.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var merged []byte
	switch a.GetPatchType() {
	case types.JSONPatchType:
		p, decodeErr := jsonpatch.DecodePatch(a.GetPatch())
		if decodeErr != nil {
			return nil, apierrors.NewBadRequest(decodeErr.Error())
		}
		merged, err = p.Apply(orig)
	case types.MergePatchType:
		merged, err = jsonpatch.MergePatch(orig, a.GetPatch())
	case types.StrategicMergePatchType:
		typed, newErr := s.scheme.New(cur.GroupVersionKind())
		if _, isUnstructured := typed.(*unstructured.Unstructured); newErr != nil || isUnstructured {
			return nil, unsupportedPatch(a.GetPatchType(), cur.GroupVersionKind().Kind)
		}
		merged, err = strategicpatch.StrategicMergePatch(orig, a.GetPatch(), typed)
	default:
		return nil, unsupportedPatch(a.GetPatchType(), cur.GroupVersionKind().Kind)
	}
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	out := &unstructured.Unstructured{}
	if err := out.UnmarshalJSON(merged); err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	if out.GetUID() != cur.GetUID() {
		return nil, apierrors.NewInvalid(cur.GroupVersionKind().GroupKind(), cur.GetName(),
			field.ErrorList{field.Invalid(field.NewPath("metadata", "uid"), out.GetUID(), "field is immutable")})
	}
	return out, nil
}

// apply runs a server-side apply. The field managed tracker computes the
// result from exactly the stored object; the upstream tracker is written only
// if the result differs from it.
func (s *apiServer) apply(a clientgotesting.PatchActionImpl) (bool, runtime.Object, error) {
	gvr, ns, name, sub := a.GetResource(), a.GetNamespace(), a.GetName(), a.GetSubresource()
	cfg := &unstructured.Unstructured{}
	if err := cfg.UnmarshalJSON(a.GetPatch()); err != nil {
		return true, nil, apierrors.NewBadRequest(err.Error())
	}
	cur, getErr := s.stored(gvr, ns, name)
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		return true, nil, getErr
	}
	var storedObj runtime.Object
	if cur != nil {
		storedObj = cur
	}
	if err := checkApplyUID(a, cfg, storedObj, getErr); err != nil {
		return true, nil, err
	}
	if cur == nil && sub == "status" {
		return true, nil, getErr
	}
	if rv := cfg.GetResourceVersion(); rv != "" && (cur == nil || rv != cur.GetResourceVersion()) {
		return true, nil, apierrors.NewConflict(gvr.GroupResource(), name,
			fmt.Errorf("the object has been modified; please apply your changes to the latest version and try again (resourceVersion %s)", rv))
	}

	// Seed the field managed tracker with the stored object as is. Its
	// Create and Update would run the field manager and record a manager
	// for the copy itself, so use the raw Delete and Add.
	if err := s.fieldManaged.Delete(gvr, ns, name); err != nil && !apierrors.IsNotFound(err) {
		return true, nil, err
	}
	if cur != nil {
		if err := s.fieldManaged.Add(cur.DeepCopy()); err != nil {
			return true, nil, err
		}
	}
	result, err := fieldManagedApply(s.crdApply, s.fieldManaged, a, cfg)
	if err != nil {
		return true, nil, err
	}

	if cur == nil {
		s.stampCreate(result)
		foldStringData(gvr, result)
		return s.invoke(clientgotesting.NewCreateAction(gvr, ns, result))
	}
	return s.write(gvr, ns, sub, cur, result)
}

// invoke runs action through the reactors that were behind this one.
func (s *apiServer) invoke(action clientgotesting.Action) (bool, runtime.Object, error) {
	for _, r := range s.rest {
		if !r.Handles(action) {
			continue
		}
		if handled, ret, err := r.React(action); handled {
			return true, ret, err
		}
	}
	return true, nil, fmt.Errorf("fake: no reactor handled %s %s", action.GetVerb(), action.GetResource())
}
