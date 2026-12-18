package fake_test

import (
	"context"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	kscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"

	"github.com/authzed/controller-idioms/client/fake"
)

// configMapsGVR is declared in example_test.go.
var deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

func semanticsClient() dynamic.Interface {
	return fake.NewClient(kscheme.Scheme, fake.WithAPIServerSemantics())
}

func toUnstructured(t *testing.T, obj runtime.Object) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	return &unstructured.Unstructured{Object: m}
}

func configMap(t *testing.T, name string, data map[string]string) *unstructured.Unstructured {
	t.Helper()
	return toUnstructured(t, &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Data:       data,
	})
}

func deployment(t *testing.T, replicas int32) *unstructured.Unstructured {
	t.Helper()
	return toUnstructured(t, &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "ns"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "d"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "d"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
			},
		},
	})
}

func rvInt(t *testing.T, u *unstructured.Unstructured) int64 {
	t.Helper()
	n, err := strconv.ParseInt(u.GetResourceVersion(), 10, 64)
	require.NoError(t, err, "resourceVersion %q", u.GetResourceVersion())
	return n
}

func TestAPIServerSemantics_Reported(t *testing.T) {
	type reporter interface{ APIServerSemantics() bool }
	r, ok := semanticsClient().(reporter)
	require.True(t, ok)
	require.True(t, r.APIServerSemantics())
	r, ok = fake.NewClient(kscheme.Scheme).(reporter)
	require.True(t, ok)
	require.False(t, r.APIServerSemantics())
}

func TestAPIServerSemantics_AssignsMetadata(t *testing.T) {
	ctx := context.Background()
	cms := semanticsClient().Resource(configMapsGVR).Namespace("ns")

	a, err := cms.Create(ctx, configMap(t, "a", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	b, err := cms.Create(ctx, configMap(t, "b", nil), metav1.CreateOptions{})
	require.NoError(t, err)

	for _, u := range []*unstructured.Unstructured{a, b} {
		require.NotEmpty(t, u.GetUID())
		ts := u.GetCreationTimestamp()
		require.False(t, ts.IsZero())
	}
	require.NotEqual(t, a.GetUID(), b.GetUID())
	require.Less(t, rvInt(t, a), rvInt(t, b))

	got, err := cms.Get(ctx, "a", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, a.GetResourceVersion(), got.GetResourceVersion())
	require.Equal(t, a.GetUID(), got.GetUID())
}

func TestAPIServerSemantics_SeedsKeepSetMetadata(t *testing.T) {
	ctx := context.Background()
	set := configMap(t, "set", nil)
	set.SetUID("seed-uid")
	set.SetGeneration(7)
	set.SetResourceVersion("40")
	created := metav1.NewTime(metav1.Now().Add(-time.Hour).Truncate(time.Second))
	set.SetCreationTimestamp(created)
	bare := configMap(t, "bare", nil)
	cms := fake.NewClient(kscheme.Scheme, fake.WithAPIServerSemantics(), fake.WithObjects(set, bare)).
		Resource(configMapsGVR).Namespace("ns")

	got, err := cms.Get(ctx, "set", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, types.UID("seed-uid"), got.GetUID())
	require.Equal(t, int64(7), got.GetGeneration())
	require.Equal(t, "40", got.GetResourceVersion())
	require.True(t, created.Equal(ptr.To(got.GetCreationTimestamp())), "creationTimestamp %v, want %v", got.GetCreationTimestamp(), created)

	got, err = cms.Get(ctx, "bare", metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, got.GetUID())
	require.Equal(t, int64(1), got.GetGeneration())
	ts := got.GetCreationTimestamp()
	require.False(t, ts.IsZero())
	require.Greater(t, rvInt(t, got), int64(40), "unset seed RV must follow the largest seed RV")

	next, err := cms.Create(ctx, configMap(t, "next", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	require.Greater(t, rvInt(t, next), rvInt(t, got))
}

func TestAPIServerSemantics_StaleUpdateConflicts(t *testing.T) {
	ctx := context.Background()
	cms := semanticsClient().Resource(configMapsGVR).Namespace("ns")

	first, err := cms.Create(ctx, configMap(t, "a", map[string]string{"k": "1"}), metav1.CreateOptions{})
	require.NoError(t, err)

	second := first.DeepCopy()
	require.NoError(t, unstructured.SetNestedField(second.Object, "2", "data", "k"))
	second, err = cms.Update(ctx, second, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Less(t, rvInt(t, first), rvInt(t, second))

	stale := first.DeepCopy()
	require.NoError(t, unstructured.SetNestedField(stale.Object, "3", "data", "k"))
	_, err = cms.Update(ctx, stale, metav1.UpdateOptions{})
	require.True(t, apierrors.IsConflict(err), "want Conflict, got %v", err)
}

func TestAPIServerSemantics_Generation(t *testing.T) {
	ctx := context.Background()
	ds := semanticsClient().Resource(deploymentsGVR).Namespace("ns")

	d, err := ds.Create(ctx, deployment(t, 1), metav1.CreateOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 1, d.GetGeneration())

	require.NoError(t, unstructured.SetNestedField(d.Object, int64(2), "spec", "replicas"))
	d, err = ds.Update(ctx, d, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 2, d.GetGeneration())

	d.SetLabels(map[string]string{"new": "label"})
	d, err = ds.Update(ctx, d, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 2, d.GetGeneration())
	require.Equal(t, "label", d.GetLabels()["new"])

	require.NoError(t, unstructured.SetNestedField(d.Object, int64(5), "status", "observedGeneration"))
	d, err = ds.UpdateStatus(ctx, d, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 2, d.GetGeneration())
}

func TestAPIServerSemantics_StatusSubresource(t *testing.T) {
	ctx := context.Background()
	ds := semanticsClient().Resource(deploymentsGVR).Namespace("ns")

	d, err := ds.Create(ctx, deployment(t, 1), metav1.CreateOptions{})
	require.NoError(t, err)

	// A status write carrying a spec change keeps the stored spec.
	require.NoError(t, unstructured.SetNestedField(d.Object, int64(9), "spec", "replicas"))
	require.NoError(t, unstructured.SetNestedField(d.Object, int64(3), "status", "replicas"))
	d, err = ds.UpdateStatus(ctx, d, metav1.UpdateOptions{})
	require.NoError(t, err)
	replicas, _, _ := unstructured.NestedInt64(d.Object, "spec", "replicas")
	require.EqualValues(t, 1, replicas)
	statusReplicas, _, _ := unstructured.NestedInt64(d.Object, "status", "replicas")
	require.EqualValues(t, 3, statusReplicas)

	// A main write carrying a status change keeps the stored status.
	require.NoError(t, unstructured.SetNestedField(d.Object, int64(7), "status", "replicas"))
	require.NoError(t, unstructured.SetNestedField(d.Object, int64(4), "spec", "replicas"))
	d, err = ds.Update(ctx, d, metav1.UpdateOptions{})
	require.NoError(t, err)
	replicas, _, _ = unstructured.NestedInt64(d.Object, "spec", "replicas")
	require.EqualValues(t, 4, replicas)
	statusReplicas, _, _ = unstructured.NestedInt64(d.Object, "status", "replicas")
	require.EqualValues(t, 3, statusReplicas)

	stored, err := ds.Get(ctx, "d", metav1.GetOptions{})
	require.NoError(t, err)
	statusReplicas, _, _ = unstructured.NestedInt64(stored.Object, "status", "replicas")
	require.EqualValues(t, 3, statusReplicas)
}

func TestAPIServerSemantics_NoOpWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		cms := semanticsClient().Resource(configMapsGVR).Namespace("ns")

		applied := configMap(t, "a", map[string]string{"k": "v"})
		data, err := applied.MarshalJSON()
		require.NoError(t, err)
		stored, err := cms.Patch(ctx, "a", types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: "m"})
		require.NoError(t, err)

		// From a list's resourceVersion, as an informer watches: a watch with
		// none first replays "a".
		list, err := cms.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		w, err := cms.Watch(ctx, metav1.ListOptions{ResourceVersion: list.GetResourceVersion()})
		require.NoError(t, err)
		defer w.Stop()

		expectNoEvent := func(what string, got *unstructured.Unstructured) {
			t.Helper()
			require.Equal(t, stored.GetResourceVersion(), got.GetResourceVersion(), what)
			synctest.Wait()
			select {
			case ev := <-w.ResultChan():
				t.Fatalf("%s: unexpected watch event %s", what, ev.Type)
			default:
			}
		}

		got, err := cms.Update(ctx, stored.DeepCopy(), metav1.UpdateOptions{})
		require.NoError(t, err)
		expectNoEvent("identical update", got)

		got, err = cms.Patch(ctx, "a", types.MergePatchType, []byte(`{"data":{"k":"v"}}`), metav1.PatchOptions{})
		require.NoError(t, err)
		expectNoEvent("identical merge patch", got)

		got, err = cms.Patch(ctx, "a", types.StrategicMergePatchType, []byte(`{"data":{"k":"v"}}`), metav1.PatchOptions{})
		require.NoError(t, err)
		expectNoEvent("identical strategic merge patch", got)

		got, err = cms.Patch(ctx, "a", types.JSONPatchType, []byte(`[{"op":"replace","path":"/data/k","value":"v"}]`), metav1.PatchOptions{})
		require.NoError(t, err)
		expectNoEvent("identical JSON patch", got)

		got, err = cms.UpdateStatus(ctx, stored.DeepCopy(), metav1.UpdateOptions{})
		require.NoError(t, err)
		expectNoEvent("identical update status", got)

		got, err = cms.Apply(ctx, "a", applied, metav1.ApplyOptions{FieldManager: "m"})
		require.NoError(t, err)
		expectNoEvent("identical apply", got)

		// A real change still writes and notifies.
		got, err = cms.Patch(ctx, "a", types.MergePatchType, []byte(`{"data":{"k":"w"}}`), metav1.PatchOptions{})
		require.NoError(t, err)
		require.Less(t, rvInt(t, stored), rvInt(t, got))
		synctest.Wait()
		select {
		case ev := <-w.ResultChan():
			require.Equal(t, got.GetResourceVersion(), ev.Object.(*unstructured.Unstructured).GetResourceVersion())
		default:
			t.Fatal("changing merge patch: no watch event")
		}
	})
}

func TestAPIServerSemantics_ApplyKeepsManagedFields(t *testing.T) {
	ctx := context.Background()
	cms := semanticsClient().Resource(configMapsGVR).Namespace("ns")

	got, err := cms.Apply(ctx, "a", configMap(t, "a", map[string]string{"k": "v"}), metav1.ApplyOptions{FieldManager: "m"})
	require.NoError(t, err)
	managers := make([]string, 0, len(got.GetManagedFields()))
	for _, mf := range got.GetManagedFields() {
		managers = append(managers, mf.Manager)
	}
	require.Contains(t, managers, "m")
	require.NotEmpty(t, got.GetUID())
	require.EqualValues(t, 1, got.GetGeneration())
}

// sameGroupCRDs are two kinds served by CRDs in one group and version, with
// the structural schema an API server gives every CRD (apiVersion, kind,
// metadata).
const sameGroupCRDs = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: alphas.example.com
spec:
  group: example.com
  names: {kind: Alpha, listKind: AlphaList, plural: alphas, singular: alpha}
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    subresources: {status: {}}
    schema:
      openAPIV3Schema:
        type: object
        properties:
          apiVersion: {type: string}
          kind: {type: string}
          metadata: {type: object}
          spec: {type: object, properties: {a: {type: string}}}
          status: {type: object, properties: {ready: {type: boolean}}}
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: betas.example.com
spec:
  group: example.com
  names: {kind: Beta, listKind: BetaList, plural: betas, singular: beta}
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    subresources: {status: {}}
    schema:
      openAPIV3Schema:
        type: object
        properties:
          apiVersion: {type: string}
          kind: {type: string}
          metadata: {type: object}
          spec: {type: object, properties: {b: {type: string}}}
          status: {type: object, properties: {phase: {type: string}}}
`

// Server-side apply to a kind that shares its group and version with another
// CRD kind types the object as its own kind, with and without API server
// semantics.
func TestApplyToOneOfSeveralCRDKindsInAGroup(t *testing.T) {
	betas := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "betas"}
	for _, semantics := range []bool{false, true} {
		opts := []fake.ClientOption{fake.WithCRDBytes([]byte(sameGroupCRDs))}
		if semantics {
			opts = append(opts, fake.WithAPIServerSemantics())
		}
		c := fake.NewClient(kscheme.Scheme, opts...).Resource(betas).Namespace("ns")
		_, err := c.Patch(t.Context(), "b", types.ApplyPatchType,
			[]byte(`{"apiVersion":"example.com/v1","kind":"Beta","metadata":{"name":"b","namespace":"ns"},"spec":{"b":"x"}}`),
			metav1.PatchOptions{FieldManager: "m"})
		require.NoError(t, err, "semantics=%v: create by apply", semantics)
		got, err := c.Patch(t.Context(), "b", types.ApplyPatchType,
			[]byte(`{"apiVersion":"example.com/v1","kind":"Beta","metadata":{"name":"b","namespace":"ns"},"spec":{"b":"y"}}`),
			metav1.PatchOptions{FieldManager: "m"})
		require.NoError(t, err, "semantics=%v: update by apply", semantics)
		require.Equal(t, "Beta", got.GetKind())
		require.Equal(t, "y", got.Object["spec"].(map[string]any)["b"])
		if semantics {
			_, err = c.Patch(t.Context(), "b", types.ApplyPatchType,
				[]byte(`{"apiVersion":"example.com/v1","kind":"Beta","metadata":{"name":"b","namespace":"ns"},"status":{"phase":"ok"}}`),
				metav1.PatchOptions{FieldManager: "s"}, "status")
			require.NoError(t, err, "status apply")
		}
	}
}

// An apply whose body names no object (a metadata-only apply, as a metadata
// client sends) applies to the object the URL names, as the API server merges
// the body into the live object: nothing is stored under an empty name. With
// no such object, the API server finds the names differ: a BadRequest.
func TestApplyWithoutNameAppliesToTheURLsObject(t *testing.T) {
	betas := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "betas"}
	for _, semantics := range []bool{false, true} {
		opts := []fake.ClientOption{fake.WithCRDBytes([]byte(sameGroupCRDs))}
		if semantics {
			opts = append(opts, fake.WithAPIServerSemantics())
		}
		client := fake.NewClient(kscheme.Scheme, opts...)
		for _, k := range []struct {
			gvr                     schema.GroupVersionResource
			apiVersion, kind, named string
		}{
			{configMapsGVR, "v1", "ConfigMap", `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"o","namespace":"ns"}}`},
			{betas, "example.com/v1", "Beta", `{"apiVersion":"example.com/v1","kind":"Beta","metadata":{"name":"o","namespace":"ns"}}`},
		} {
			c := client.Resource(k.gvr).Namespace("ns")
			_, err := c.Patch(t.Context(), "o", types.ApplyPatchType, []byte(k.named), metav1.PatchOptions{FieldManager: "create"})
			require.NoError(t, err)
			unnamed := `{"apiVersion":"` + k.apiVersion + `","kind":"` + k.kind + `","metadata":{"labels":{"a":"b"}}}`
			got, err := c.Patch(t.Context(), "o", types.ApplyPatchType, []byte(unnamed), metav1.PatchOptions{FieldManager: "labeller"})
			require.NoError(t, err, "semantics=%v %s", semantics, k.kind)
			require.Equal(t, "o", got.GetName())
			require.Equal(t, map[string]string{"a": "b"}, got.GetLabels(), "semantics=%v %s: the result", semantics, k.kind)
			stored, err := c.Get(t.Context(), "o", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, map[string]string{"a": "b"}, stored.GetLabels(), "semantics=%v %s: the stored object", semantics, k.kind)
			list, err := c.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, list.Items, 1, "semantics=%v %s: nothing stored under an empty name", semantics, k.kind)

			_, err = c.Patch(t.Context(), "missing", types.ApplyPatchType, []byte(unnamed), metav1.PatchOptions{FieldManager: "labeller"})
			require.True(t, apierrors.IsBadRequest(err), "semantics=%v %s: %v", semantics, k.kind, err)
		}
	}
}

// A delete of an object with finalizers only marks it; the object goes once
// a write removes its last finalizer.
func TestAPIServerSemantics_Finalizers(t *testing.T) {
	ctx := t.Context()
	c := semanticsClient().Resource(configMapsGVR).Namespace("ns")
	cm := configMap(t, "cm", nil)
	cm.SetFinalizers([]string{"example.com/a", "example.com/b"})
	_, err := c.Create(ctx, cm, metav1.CreateOptions{})
	require.NoError(t, err)

	require.NoError(t, c.Delete(ctx, "cm", metav1.DeleteOptions{}))
	marked, err := c.Get(ctx, "cm", metav1.GetOptions{})
	require.NoError(t, err, "an object with finalizers is kept")
	require.NotNil(t, marked.GetDeletionTimestamp())

	// A second delete changes nothing.
	require.NoError(t, c.Delete(ctx, "cm", metav1.DeleteOptions{}))
	again, err := c.Get(ctx, "cm", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, marked.GetResourceVersion(), again.GetResourceVersion())

	// A write that drops the deletion timestamp keeps it.
	again.SetDeletionTimestamp(nil)
	again.SetFinalizers([]string{"example.com/b"})
	updated, err := c.Update(ctx, again, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NotNil(t, updated.GetDeletionTimestamp())

	// Removing the last finalizer deletes it. The write is stored first, so
	// it returns, and watchers see, a new resourceVersion.
	updated.SetFinalizers(nil)
	last, err := c.Update(ctx, updated, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Greater(t, rvInt(t, last), rvInt(t, updated))
	_, err = c.Get(ctx, "cm", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "got %v", err)

	// Without finalizers, delete is immediate.
	_, err = c.Create(ctx, configMap(t, "plain", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.Delete(ctx, "plain", metav1.DeleteOptions{}))
	_, err = c.Get(ctx, "plain", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}

// A Secret's stringData is merged into its data on every write, and never
// stored, as the API server does.
func TestAPIServerSemantics_SecretStringData(t *testing.T) {
	ctx := context.Background()
	secretsGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	c := semanticsClient().Resource(secretsGVR).Namespace("ns")
	secret := func(name string, data map[string][]byte, stringData map[string]string) *unstructured.Unstructured {
		return toUnstructured(t, &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Data:       data,
			StringData: stringData,
		})
	}
	read := func(name string) *corev1.Secret {
		u, err := c.Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		out := &corev1.Secret{}
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, out))
		return out
	}

	_, err := c.Create(ctx, secret("created", map[string][]byte{"a": []byte("1"), "b": []byte("old")}, map[string]string{"b": "2"}), metav1.CreateOptions{})
	require.NoError(t, err)
	got := read("created")
	require.Equal(t, map[string][]byte{"a": []byte("1"), "b": []byte("2")}, got.Data)
	require.Empty(t, got.StringData)

	u := secret("created", got.Data, map[string]string{"c": "3"})
	u.SetResourceVersion(got.ResourceVersion)
	_, err = c.Update(ctx, u, metav1.UpdateOptions{})
	require.NoError(t, err)
	got = read("created")
	require.Equal(t, map[string][]byte{"a": []byte("1"), "b": []byte("2"), "c": []byte("3")}, got.Data)
	require.Empty(t, got.StringData)

	body, err := secret("applied", nil, map[string]string{"k": "v"}).MarshalJSON()
	require.NoError(t, err)
	_, err = c.Patch(ctx, "applied", types.ApplyPatchType, body, metav1.PatchOptions{FieldManager: "m"})
	require.NoError(t, err)
	got = read("applied")
	require.Equal(t, map[string][]byte{"k": []byte("v")}, got.Data)
	require.Empty(t, got.StringData)

	body, err = secret("applied", nil, map[string]string{"k": "w"}).MarshalJSON()
	require.NoError(t, err)
	_, err = c.Patch(ctx, "applied", types.ApplyPatchType, body, metav1.PatchOptions{FieldManager: "m"})
	require.NoError(t, err)
	require.Equal(t, map[string][]byte{"k": []byte("w")}, read("applied").Data)
}
