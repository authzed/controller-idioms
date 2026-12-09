package client_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	clienttesting "k8s.io/client-go/testing"

	"github.com/authzed/controller-idioms/client"
	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/typed"
)

var configMapGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func configMap(namespace, name string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Data:       data,
	}
}

func TestTypedGet(t *testing.T) {
	dyn := clientfake.NewFakeDynamicClient(newScheme(t), configMap("ns", "cm", map[string]string{"k": "v"}))
	cms := client.For[*corev1.ConfigMap](dyn, configMapGVR)

	cm, err := cms.Get(context.Background(), "ns", "cm", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "cm", cm.Name)
	require.Equal(t, map[string]string{"k": "v"}, cm.Data)

	missing, err := cms.Get(context.Background(), "ns", "other", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "got %v", err)
	require.Nil(t, missing)
}

func TestTypedList(t *testing.T) {
	dyn := clientfake.NewFakeDynamicClient(newScheme(t),
		configMap("a", "one", nil), configMap("a", "two", nil), configMap("b", "three", nil))
	cms := client.For[*corev1.ConfigMap](dyn, configMapGVR)

	inA, err := cms.List(context.Background(), "a", metav1.ListOptions{})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"one", "two"}, names(inA))

	all, err := cms.List(context.Background(), "", metav1.ListOptions{})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"one", "two", "three"}, names(all))
}

func TestTypedPatch(t *testing.T) {
	dyn := clientfake.NewFakeDynamicClient(newScheme(t), configMap("ns", "cm", map[string]string{"k": "v"}))
	cms := client.For[*corev1.ConfigMap](dyn, configMapGVR)

	cm, err := cms.Patch(context.Background(), "ns", "cm", types.MergePatchType,
		[]byte(`{"data":{"k":"patched"}}`), metav1.PatchOptions{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"k": "patched"}, cm.Data)
}

// expiring is an apply configuration with a field that converts itself to
// unstructured as something other than its JSON.
type expiring struct {
	*applycorev1.ConfigMapApplyConfiguration
	Expire rawDuration `json:"expire"`
}

type rawDuration struct{ Raw []byte }

func (d rawDuration) MarshalJSON() ([]byte, error) { return d.Raw, nil }

func (d rawDuration) ToUnstructured() any { return d.Raw }

func TestTypedApplySendsJSONAndReturnsK(t *testing.T) {
	dyn := clientfake.NewFakeDynamicClient(newScheme(t))
	var body []byte
	var subresource string
	rp, ok := dyn.(interface {
		PrependReactor(verb, resource string, reaction clienttesting.ReactionFunc)
	})
	require.True(t, ok)
	rp.PrependReactor("patch", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		body = action.(clienttesting.PatchAction).GetPatch()
		subresource = action.GetSubresource()
		return true, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "cm", "namespace": "ns", "resourceVersion": "7"},
			"data":     map[string]any{"k": "v"},
		}}, nil
	})
	cms := client.For[*corev1.ConfigMap](dyn, configMapGVR)

	cfg := &expiring{
		ConfigMapApplyConfiguration: applycorev1.ConfigMap("cm", "ns").WithData(map[string]string{"k": "v"}),
		Expire:                      rawDuration{Raw: []byte(`"720h"`)},
	}
	cm, err := cms.Apply(context.Background(), "ns", "cm", cfg,
		metav1.ApplyOptions{FieldManager: "test", Force: true}, "status")
	require.NoError(t, err)
	require.Equal(t, "7", cm.ResourceVersion)
	require.Equal(t, map[string]string{"k": "v"}, cm.Data)
	require.Equal(t, "status", subresource)

	var sent map[string]any
	require.NoError(t, json.Unmarshal(body, &sent))
	require.Equal(t, "720h", sent["expire"])
	require.Equal(t, "ConfigMap", sent["kind"])
}

func TestDecode(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cm", "namespace": "ns"},
		"data":     map[string]any{"k": "v"},
	}}
	cm, err := client.Decode[*corev1.ConfigMap](u)
	require.NoError(t, err)
	require.Equal(t, "cm", cm.Name)
	require.Equal(t, map[string]string{"k": "v"}, cm.Data)

	_, err = client.Decode[*corev1.ConfigMap](&unstructured.Unstructured{Object: map[string]any{"data": "not a map"}})
	require.Error(t, err)
}

// freeform has a field with no fixed schema.
type freeform struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Mode              string         `json:"mode"`
	Extra             map[string]any `json:"extra"`
}

func (f *freeform) DeepCopyObject() runtime.Object {
	out := *f
	return &out
}

// Decode reads an object the way a cache read does: field names match
// case-sensitively, and a whole number in a free-form field stays an int64.
func TestDecodeMatchesCacheReads(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.authzed.com/v1", "kind": "Freeform",
		"metadata": map[string]any{"name": "f"},
		"MODE":     "fast",
		"extra":    map[string]any{"replicas": int64(3)},
	}}
	live, err := client.Decode[*freeform](u)
	require.NoError(t, err)
	cached, err := typed.UnstructuredObjToTypedObj[*freeform](u)
	require.NoError(t, err)

	require.Equal(t, cached.Mode, live.Mode)
	require.Empty(t, live.Mode)
	require.IsType(t, int64(0), live.Extra["replicas"])
	require.EqualValues(t, 3, live.Extra["replicas"])
}

func names(cms []*corev1.ConfigMap) []string {
	out := make([]string, 0, len(cms))
	for _, cm := range cms {
		out = append(out, cm.Name)
	}
	return out
}
