package fake_test

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/authzed/controller-idioms/client/fake"
)

var configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

// A controller owns one key of a ConfigMap and sets it with server-side
// apply. Someone else adds a key with a plain Update. The controller's next
// apply changes its own key and keeps theirs, as on a real API server.
func Example() {
	ctx := context.Background()
	configMaps := fake.NewClient(scheme.Scheme).Resource(configMapsGVR).Namespace("default")
	byController := metav1.ApplyOptions{FieldManager: "controller"}

	_, _ = configMaps.Apply(ctx, "settings", settings("fast"), byController)

	cm, _ := configMaps.Get(ctx, "settings", metav1.GetOptions{})
	_ = unstructured.SetNestedField(cm.Object, "on", "data", "debug")
	_, _ = configMaps.Update(ctx, cm, metav1.UpdateOptions{})

	applied, _ := configMaps.Apply(ctx, "settings", settings("slow"), byController)
	data, _, _ := unstructured.NestedStringMap(applied.Object, "data")
	fmt.Println("mode:", data["mode"], "debug:", data["debug"])

	// Output:
	// mode: slow debug: on
}

// An apply is a patch action like any other write: it shows up in Actions,
// and a reactor can fail it to test a controller's error path.
func Example_applyIsAnAction() {
	ctx := context.Background()
	client := fake.NewClient(scheme.Scheme)
	configMaps := client.Resource(configMapsGVR).Namespace("default")

	_, _ = configMaps.Apply(ctx, "settings", settings("fast"), metav1.ApplyOptions{FieldManager: "controller"})
	for _, action := range client.(fakeClient).Actions() {
		fmt.Println(action.GetVerb(), action.GetResource().Resource, action.(clienttesting.PatchAction).GetPatchType())
	}

	client.(fakeClient).PrependReactor("patch", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("etcd is down")
	})
	_, err := configMaps.Apply(ctx, "settings", settings("slow"), metav1.ApplyOptions{FieldManager: "controller"})
	fmt.Println("apply:", err)

	// Output:
	// patch configmaps application/apply-patch+yaml
	// apply: etcd is down
}

// A strategic merge patch to a built-in kind merges lists by their merge key:
// adding an owner reference leaves the others in place.
func Example_strategicMergePatch() {
	ctx := context.Background()
	client := fake.NewClient(scheme.Scheme, fake.WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace:       "default",
		Name:            "settings",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "web", UID: "uid-web"}},
	}}))
	configMaps := client.Resource(configMapsGVR).Namespace("default")

	patch := []byte(`{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"Pod","name":"api","uid":"uid-api"}]}}`)
	patched, _ := configMaps.Patch(ctx, "settings", types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	for _, owner := range patched.GetOwnerReferences() {
		fmt.Println("owner:", owner.Name)
	}

	// Output:
	// owner: api
	// owner: web
}

// A real API server serves a CRD's resources with JSON patch, merge patch and
// apply, never strategic merge patch: that is a 415. The fake refuses it the
// same way for resources registered with WithCRDs. A merge patch works.
func ExampleWithCRDs_strategicMergePatch() {
	ctx := context.Background()
	gadgetsGVR := schema.GroupVersionResource{Group: "toys.example.com", Version: "v1", Resource: "gadgets"}
	gadgets := fake.NewClient(runtime.NewScheme(), fake.WithCRDs(gadgetCRD())).Resource(gadgetsGVR).Namespace("default")

	gadget := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "toys.example.com/v1",
		"kind":       "Gadget",
		"metadata":   map[string]any{"name": "spinner"},
		"spec":       map[string]any{"color": "red"},
	}}
	_, _ = gadgets.Create(ctx, gadget, metav1.CreateOptions{})

	patch := []byte(`{"spec":{"color":"blue"}}`)
	_, err := gadgets.Patch(ctx, "spinner", types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	fmt.Println("strategic merge patch:", apierrors.ReasonForError(err))

	patched, _ := gadgets.Patch(ctx, "spinner", types.MergePatchType, patch, metav1.PatchOptions{})
	color, _, _ := unstructured.NestedString(patched.Object, "spec", "color")
	fmt.Println("merge patch: color", color)

	// Output:
	// strategic merge patch: UnsupportedMediaType
	// merge patch: color blue
}

// fakeClient is the part of the fake's client that records actions and runs
// reactors.
type fakeClient interface {
	Actions() []clienttesting.Action
	PrependReactor(verb, resource string, reaction clienttesting.ReactionFunc)
}

// settings is the apply configuration for the "settings" ConfigMap with the
// given mode.
func settings(mode string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "settings", "namespace": "default"},
		"data":       map[string]any{"mode": mode},
	}}
}

// gadgetCRD is a minimal CRD for the Gadget kind of toys.example.com.
func gadgetCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "gadgets.toys.example.com"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "toys.example.com",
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
}
