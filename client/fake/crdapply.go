package fake

import (
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	clientgotesting "k8s.io/client-go/testing"
)

// crdApplier runs server-side apply for resources served by a CRD with a CRD
// field manager, as the API server does. The field managed tracker's own
// field manager converts through the scheme, where every CRD kind is the one
// Go type unstructured.Unstructured: converting an object to its version picks
// the first kind of that group and version, so with two CRD kinds in a group
// an apply could type the live object as the wrong kind and fail.
type crdApplier struct {
	typeConverter managedfields.TypeConverter
	kinds         map[schema.GroupVersionResource]schema.GroupVersionKind
}

func newCRDApplier(typeConverter managedfields.TypeConverter, crds []*apiextensionsv1.CustomResourceDefinition) *crdApplier {
	a := &crdApplier{typeConverter: typeConverter, kinds: map[schema.GroupVersionResource]schema.GroupVersionKind{}}
	for _, crd := range crds {
		for _, v := range crd.Spec.Versions {
			gvr := schema.GroupVersionResource{Group: crd.Spec.Group, Version: v.Name, Resource: crd.Spec.Names.Plural}
			a.kinds[gvr] = schema.GroupVersionKind{Group: crd.Spec.Group, Version: v.Name, Kind: crd.Spec.Names.Kind}
		}
	}
	return a
}

// apply applies cfg to the object tracker holds for action, stores the result
// there, and returns it. ok is false when the resource is not served by a CRD.
func (a *crdApplier) apply(tracker clientgotesting.ObjectTracker, action clientgotesting.PatchActionImpl, cfg *unstructured.Unstructured) (result *unstructured.Unstructured, ok bool, err error) {
	if a == nil {
		return nil, false, nil
	}
	gvr, ns, name := action.GetResource(), action.GetNamespace(), action.GetName()
	gvk, ok := a.kinds[gvr]
	if !ok {
		return nil, false, nil
	}
	fm, err := managedfields.NewDefaultCRDFieldManager(a.typeConverter, unstructuredConvertor{}, unstructuredDefaulter{}, unstructuredCreater{}, gvk, gvk.GroupVersion(), "", nil)
	if err != nil {
		return nil, true, err
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvk)
	exists := true
	stored, getErr := tracker.Get(gvr, ns, name)
	switch {
	case apierrors.IsNotFound(getErr):
		exists = false
	case getErr != nil:
		return nil, true, getErr
	default:
		u, err := asUnstructured(stored)
		if err != nil {
			return nil, true, err
		}
		live = u.DeepCopy()
	}
	force := action.PatchOptions.Force != nil && *action.PatchOptions.Force
	out, err := fm.Apply(live, cfg, action.PatchOptions.FieldManager, force)
	if err != nil {
		return nil, true, err
	}
	result, err = asUnstructured(out)
	if err != nil {
		return nil, true, err
	}
	result.SetGroupVersionKind(gvk)
	if ns != "" {
		result.SetNamespace(ns)
	}
	// Store it raw: the tracker's Create and Update would run its own field
	// manager over it again.
	if exists {
		if err := tracker.Delete(gvr, ns, name); err != nil {
			return nil, true, err
		}
	}
	if err := tracker.Add(result.DeepCopy()); err != nil {
		return nil, true, err
	}
	return result, true, nil
}

func asUnstructured(obj runtime.Object) (*unstructured.Unstructured, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return u, nil
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}

// unstructuredConvertor converts only between an object and its own version,
// which is all a CRD with one version needs.
type unstructuredConvertor struct{}

func (unstructuredConvertor) Convert(in, out, _ any) error {
	src, ok := in.(*unstructured.Unstructured)
	dst, ok2 := out.(*unstructured.Unstructured)
	if !ok || !ok2 {
		return fmt.Errorf("fake: cannot convert %T to %T", in, out)
	}
	dst.Object = src.DeepCopy().Object
	return nil
}

func (unstructuredConvertor) ConvertToVersion(in runtime.Object, gv runtime.GroupVersioner) (runtime.Object, error) {
	u, ok := in.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("fake: cannot convert %T", in)
	}
	out := u.DeepCopy()
	if target, ok := gv.KindForGroupVersionKinds([]schema.GroupVersionKind{u.GroupVersionKind()}); ok {
		out.SetGroupVersionKind(target)
	}
	return out, nil
}

func (unstructuredConvertor) ConvertFieldLabel(_ schema.GroupVersionKind, label, value string) (string, string, error) {
	return label, value, nil
}

type unstructuredDefaulter struct{}

func (unstructuredDefaulter) Default(runtime.Object) {}

type unstructuredCreater struct{}

func (unstructuredCreater) New(gvk schema.GroupVersionKind) (runtime.Object, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u, nil
}
