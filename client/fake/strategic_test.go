package fake

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
)

// A strategic merge patch on a type the scheme knows merges lists by their
// merge key, as the API server does: this is how controllers add and remove
// one owner reference without touching the others.
func TestStrategicMergePatchOwnerReferences(t *testing.T) {
	rsGVR := appsv1.SchemeGroupVersion.WithResource("replicasets")
	rs := &appsv1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "rs", Namespace: "ns", UID: "rs-uid",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid"}},
		},
		Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To[int32](3)},
	}
	client := NewFakeDynamicClient(kscheme.Scheme, rs)
	patch := func(body string) (*unstructured.Unstructured, error) {
		return client.Resource(rsGVR).Namespace("ns").Patch(t.Context(), "rs", types.StrategicMergePatchType, []byte(body), metav1.PatchOptions{})
	}
	owners := func(u *unstructured.Unstructured) []types.UID {
		out := make([]types.UID, 0, len(u.GetOwnerReferences()))
		for _, ref := range u.GetOwnerReferences() {
			out = append(out, ref.UID)
		}
		return out
	}

	added, err := patch(`{"metadata":{"uid":"rs-uid","ownerReferences":[{"apiVersion":"apps/v1","kind":"Deployment","name":"d","uid":"d-uid","controller":true}]}}`)
	require.NoError(t, err)
	require.ElementsMatch(t, []types.UID{"other-uid", "d-uid"}, owners(added), "the new reference is merged in by uid")
	replicas, _, _ := unstructured.NestedInt64(added.Object, "spec", "replicas")
	require.EqualValues(t, 3, replicas, "fields the patch does not name are kept")

	removed, err := patch(`{"metadata":{"uid":"rs-uid","ownerReferences":[{"$patch":"delete","uid":"d-uid"}]}}`)
	require.NoError(t, err)
	require.Equal(t, []types.UID{"other-uid"}, owners(removed))

	live, err := client.Resource(rsGVR).Namespace("ns").Get(t.Context(), "rs", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []types.UID{"other-uid"}, owners(live), "the patch is stored")

	_, err = patch(`{"metadata":{"uid":"another-uid","ownerReferences":[{"$patch":"delete","uid":"other-uid"}]}}`)
	require.True(t, apierrors.IsInvalid(err), "a uid that is not the object's is an immutable-field change: %v", err)

	_, err = client.Resource(rsGVR).Namespace("ns").Patch(t.Context(), "missing", types.StrategicMergePatchType, []byte(`{}`), metav1.PatchOptions{})
	require.True(t, apierrors.IsNotFound(err), "%v", err)
}

// gadget is a Go type for a custom kind, with a list the strategic merge
// patch could merge by name.
type gadget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              gadgetSpec `json:"spec"`
}

type gadgetSpec struct {
	Parts []gadgetPart `json:"parts,omitempty" patchMergeKey:"name" patchStrategy:"merge"`
}

type gadgetPart struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

func (g *gadget) DeepCopyObject() runtime.Object {
	c := *g
	g.DeepCopyInto(&c.ObjectMeta)
	c.Spec.Parts = slices.Clone(g.Spec.Parts)
	return &c
}

var (
	gadgetGVK = schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Gadget"}
	gadgetGVR = schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "gadgets"}
)

func gadgetScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, kscheme.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(gadgetGVK, &gadget{})
	return scheme
}

func gadgetSeed() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.com/v1",
		"kind":       "Gadget",
		"metadata":   map[string]any{"name": "g", "namespace": "ns"},
		"spec": map[string]any{"parts": []any{
			map[string]any{"name": "a", "size": int64(1)},
			map[string]any{"name": "b", "size": int64(2)},
		}},
	}}
}

func gadgetParts(t *testing.T, u *unstructured.Unstructured) []any {
	t.Helper()
	parts, _, err := unstructured.NestedSlice(u.Object, "spec", "parts")
	require.NoError(t, err)
	return parts
}

// The API server serves a CRD's resources with JSON patch, merge patch and
// apply only (apiextensions-apiserver customresource_handler.go): a strategic
// merge patch is a 415, even when the client's scheme has a Go type for the
// kind. Both modes of the fake reject it for resources registered as CRDs.
func TestStrategicMergePatchOnCRDIsUnsupported(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "gadgets.example.com"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "Gadget", ListKind: "GadgetList", Plural: "gadgets", Singular: "gadget"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type:                   "object",
					XPreserveUnknownFields: ptr.To(true),
				}},
			}},
		},
	}
	for name, mode := range map[string][]ClientOption{
		"default":   nil,
		"apiserver": {WithAPIServerSemantics()},
	} {
		t.Run(name, func(t *testing.T) {
			opts := append([]ClientOption{WithCRDs(crd), WithObjects(gadgetSeed())}, mode...)
			gadgets := NewClient(gadgetScheme(t), opts...).Resource(gadgetGVR).Namespace("ns")

			_, err := gadgets.Patch(t.Context(), "g", types.StrategicMergePatchType, []byte(`{"spec":{"parts":[{"name":"c","size":3}]}}`), metav1.PatchOptions{})
			require.True(t, apierrors.IsUnsupportedMediaType(err), "%v", err)
			_, err = gadgets.Patch(t.Context(), "missing", types.StrategicMergePatchType, []byte(`{}`), metav1.PatchOptions{})
			require.True(t, apierrors.IsUnsupportedMediaType(err), "the patch type is checked before the object is looked up: %v", err)

			live, err := gadgets.Get(t.Context(), "g", metav1.GetOptions{})
			require.NoError(t, err)
			require.Len(t, gadgetParts(t, live), 2, "a rejected patch stores nothing")

			merged, err := gadgets.Patch(t.Context(), "g", types.MergePatchType, []byte(`{"spec":{"parts":[{"name":"c","size":3}]}}`), metav1.PatchOptions{})
			require.NoError(t, err)
			require.Equal(t, []any{map[string]any{"name": "c", "size": int64(3)}}, gadgetParts(t, merged), "a merge patch replaces the list")
		})
	}
}

// A kind with a Go type that is not registered as a CRD may be served by an
// aggregated API server, which does accept strategic merge patches: the fake
// merges the list by its merge key.
func TestStrategicMergePatchOnNonCRDCustomKind(t *testing.T) {
	for name, mode := range map[string][]ClientOption{
		"default":   nil,
		"apiserver": {WithAPIServerSemantics()},
	} {
		t.Run(name, func(t *testing.T) {
			opts := append([]ClientOption{
				WithCustomGVRMappings(map[schema.GroupVersionResource]string{gadgetGVR: "GadgetList"}),
				WithObjects(gadgetSeed()),
			}, mode...)
			gadgets := NewClient(gadgetScheme(t), opts...).Resource(gadgetGVR).Namespace("ns")

			patched, err := gadgets.Patch(t.Context(), "g", types.StrategicMergePatchType, []byte(`{"spec":{"parts":[{"name":"c","size":3}]}}`), metav1.PatchOptions{})
			require.NoError(t, err)
			require.Len(t, gadgetParts(t, patched), 3, "the new part is merged in by name")
		})
	}
}
