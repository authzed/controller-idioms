package patches

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	proto "k8s.io/kube-openapi/pkg/util/proto"

	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// stubSchemaLookup is a minimal SchemaLookup that ignores the requested GVK
// and always returns the same (possibly nil) schema -- sufficient for
// exercising Apply's strategic-merge path against a single known kind
// without depending on kubectl's openapi.Resources.
type stubSchemaLookup struct {
	schema proto.Schema
}

func (s stubSchemaLookup) LookupResource(_ schema.GroupVersionKind) proto.Schema {
	return s.schema
}

// newContainerMergeSchema hand-builds a kube-openapi proto.Schema graph
// shaped like corev1.PodSpec, with the "containers" field carrying the
// x-kubernetes-patch-strategy=merge / x-kubernetes-patch-merge-key=name
// vendor extensions real generated OpenAPI carries for that field. This is
// built directly out of k8s.io/kube-openapi/pkg/util/proto's exported struct
// types (proto.Kind, proto.Array, proto.Primitive), sidestepping the
// gnostic-models openapi_v2.Document parsing proto.NewOpenAPIData would
// otherwise require -- no kubectl dependency, no embedded swagger fixture.
// This is a minimal proto.Schema stub, built cheaply, in place of a full
// kubectl-shaped openapi.Resources. It exercises the real strategicpatch
// merge-by-key algorithm (see TestApply_StrategicMergePatch_MergesListByKey),
// not just a lookup-miss stand-in.
func newContainerMergeSchema() proto.Schema {
	container := &proto.Kind{
		Fields: map[string]proto.Schema{
			"name":  &proto.Primitive{Type: "string"},
			"image": &proto.Primitive{Type: "string"},
		},
	}
	containers := &proto.Array{
		Extensions: map[string]any{
			"x-kubernetes-patch-strategy":  "merge",
			"x-kubernetes-patch-merge-key": "name",
		},
		SubType: container,
	}
	podSpec := &proto.Kind{
		Fields: map[string]proto.Schema{
			"containers": containers,
		},
	}
	return &proto.Kind{
		Fields: map[string]proto.Schema{
			"spec": podSpec,
		},
	}
}

func newTestPod() *applycorev1.PodApplyConfiguration {
	return applycorev1.Pod("web", "default").
		WithSpec(applycorev1.PodSpec().WithContainers(
			applycorev1.Container().WithName("app").WithImage("app:v1"),
			applycorev1.Container().WithName("sidecar").WithImage("sidecar:v1"),
		))
}

// TestApply_StrategicMergePatch_MergesListByKey verifies the SMP path
// against a real (hand-built) schema: a patch touching only the "app"
// container merges into the containers list by its "name" merge key,
// leaving "sidecar" untouched -- the defining behavior of a strategic merge
// patch as opposed to a generic JSON merge or a wholesale replace.
func TestApply_StrategicMergePatch_MergesListByKey(t *testing.T) {
	obj := newTestPod()
	p := Patch{Kind: "Pod", Patch: json.RawMessage(`{"spec":{"containers":[{"name":"app","image":"app:v2"}]}}`)}

	out := &applycorev1.PodApplyConfiguration{}
	count, changed, err := Apply(obj, out, []Patch{p}, stubSchemaLookup{schema: newContainerMergeSchema()})
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.True(t, changed)
	require.Len(t, out.Spec.Containers, 2, "merge-by-key should retain the untouched sidecar container")

	byName := map[string]string{}
	for _, c := range out.Spec.Containers {
		byName[*c.Name] = *c.Image
	}
	require.Equal(t, "app:v2", byName["app"])
	require.Equal(t, "sidecar:v1", byName["sidecar"], "sidecar should be untouched by the merge")
}

// TestApply_StrategicMergePatch_NilSchemaReplacesListWholesale documents the
// degraded (but still successful) behavior when SchemaLookup returns a nil
// schema for the object's GVK. A nil schema is tolerated: kubectl's
// openapi.Resources.LookupResource returns nil rather than an error for an
// unknown GVK, and strategicpatch.NewPatchMetaFromOpenAPI(nil) does not
// error either. With no field-level merge metadata to consult,
// strategicpatch falls back to its default list handling, which replaces
// the list wholesale instead of merging by key.
func TestApply_StrategicMergePatch_NilSchemaReplacesListWholesale(t *testing.T) {
	obj := newTestPod()
	p := Patch{Kind: "Pod", Patch: json.RawMessage(`{"spec":{"containers":[{"name":"app","image":"app:v2"}]}}`)}

	out := &applycorev1.PodApplyConfiguration{}
	count, changed, err := Apply(obj, out, []Patch{p}, stubSchemaLookup{schema: nil})
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.True(t, changed)
	require.Len(t, out.Spec.Containers, 1, "without merge metadata the list is replaced wholesale, dropping sidecar")
	require.Equal(t, "app", *out.Spec.Containers[0].Name)
	require.Equal(t, "app:v2", *out.Spec.Containers[0].Image)
}

// TestApply_JSON6902Operation verifies that a Patch whose body decodes as a
// jsonpatch.Operation (has a recognized "op" field) is applied as a single
// JSON6902 operation rather than a strategic merge fragment.
func TestApply_JSON6902Operation(t *testing.T) {
	obj := applycorev1.Pod("web", "default").WithAnnotations(map[string]string{"keep": "me"})
	p := Patch{Kind: "Pod", Patch: json.RawMessage(`{"op":"add","path":"/metadata/annotations/added","value":"yes"}`)}

	out := &applycorev1.PodApplyConfiguration{}
	count, changed, err := Apply(obj, out, []Patch{p}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.True(t, changed)
	require.Equal(t, "yes", out.Annotations["added"])
	require.Equal(t, "me", out.Annotations["keep"], "the 6902 add should not disturb the existing annotation")
}

// TestApply_WildcardMatchesAllKinds verifies that a Patch with Kind "*"
// applies regardless of the object's actual kind.
func TestApply_WildcardMatchesAllKinds(t *testing.T) {
	// WithAnnotations must be seeded with a non-empty map: an empty map is
	// "omitempty"-elided from the JSON encoding entirely, so a JSON6902 add
	// under "/metadata/annotations/..." would fail with a missing-parent-path
	// error rather than exercising the wildcard match this test is about.
	obj := applycorev1.Pod("web", "default").WithAnnotations(map[string]string{"keep": "me"})
	p := Patch{Kind: "*", Patch: json.RawMessage(`{"op":"add","path":"/metadata/annotations/added","value":"yes"}`)}

	out := &applycorev1.PodApplyConfiguration{}
	count, changed, err := Apply(obj, out, []Patch{p}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.True(t, changed)
	require.Equal(t, "yes", out.Annotations["added"])
}

// TestApply_NonMatchingKindLeavesObjectUntouched verifies that a Patch whose
// Kind doesn't match the object's kind (and isn't the wildcard) is skipped
// entirely: zero patches applied, no reported change, and out carries
// exactly object's own content.
func TestApply_NonMatchingKindLeavesObjectUntouched(t *testing.T) {
	obj := applycorev1.Pod("web", "default")
	p := Patch{Kind: "Deployment", Patch: json.RawMessage(`{"op":"add","path":"/metadata/annotations/added","value":"yes"}`)}

	out := &applycorev1.PodApplyConfiguration{}
	count, changed, err := Apply(obj, out, []Patch{p}, nil)
	require.NoError(t, err)
	require.Equal(t, 0, count)
	require.False(t, changed)
	require.Equal(t, obj, out)
}

// TestApply_MixedValidAndInvalidPatches_AppliesValidAggregatesError verifies
// that a failing patch doesn't stop the remaining patches from being
// attempted: the valid patch's effect is still present in out, and the
// error return aggregates the failing patch's error.
func TestApply_MixedValidAndInvalidPatches_AppliesValidAggregatesError(t *testing.T) {
	// See the identical comment in TestApply_WildcardMatchesAllKinds: the
	// seeded annotation keeps "/metadata/annotations" present in the JSON so
	// the valid patch's add operation has a parent path to add into.
	obj := applycorev1.Pod("web", "default").WithAnnotations(map[string]string{"keep": "me"})
	invalid := Patch{Kind: "Pod", Patch: json.RawMessage(`{not valid`)}
	valid := Patch{Kind: "Pod", Patch: json.RawMessage(`{"op":"add","path":"/metadata/annotations/added","value":"yes"}`)}

	out := &applycorev1.PodApplyConfiguration{}
	count, changed, err := Apply(obj, out, []Patch{invalid, valid}, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, "error decoding patch 0")
	require.Equal(t, 1, count, "only the valid patch should count as applied")
	require.True(t, changed)
	require.Equal(t, "yes", out.Annotations["added"])
}

// kindAPIVersionGetterOnly implements kindAPIVersionGetter but its own JSON
// encoding carries no "kind"/"apiVersion" fields at all -- so the
// marshal-based fallback sniff (unmarshalling into
// applymetav1.TypeMetaApplyConfiguration) would fail outright with "object
// doesn't specify kind" if it ran. A successful Apply against this type
// therefore proves detectKind used the getter assertion, not the marshal
// fallback.
type kindAPIVersionGetterOnly struct {
	Value string `json:"value"`
}

func (o *kindAPIVersionGetterOnly) GetKind() *string {
	k := "Widget"
	return &k
}

func (o *kindAPIVersionGetterOnly) GetAPIVersion() *string {
	v := "example.com/v1"
	return &v
}

func TestApply_KindDetection_PrefersGetterOverMarshalSniff(t *testing.T) {
	obj := &kindAPIVersionGetterOnly{Value: "x"}
	p := Patch{Kind: "Widget", Patch: json.RawMessage(`{"op":"replace","path":"/value","value":"y"}`)}

	out := &kindAPIVersionGetterOnly{}
	count, changed, err := Apply(obj, out, []Patch{p}, nil)
	require.NoError(t, err, "a marshal-sniff fallback would have failed here since this type never encodes a kind field")
	require.Equal(t, 1, count)
	require.True(t, changed)
	require.Equal(t, "y", out.Value)
}

// plainKindedObject has no kindAPIVersionGetter methods at all, so
// detectKind must fall back to the marshal-based sniff to determine its
// kind from the "kind"/"apiVersion" JSON fields.
type plainKindedObject struct {
	Kind       string `json:"kind,omitempty"`
	APIVersion string `json:"apiVersion,omitempty"`
	Value      string `json:"value"`
}

func TestApply_KindDetection_FallsBackToMarshalSniffForPlainStruct(t *testing.T) {
	obj := &plainKindedObject{Kind: "Plain", APIVersion: "v1", Value: "x"}
	p := Patch{Kind: "Plain", Patch: json.RawMessage(`{"op":"replace","path":"/value","value":"y"}`)}

	out := &plainKindedObject{}
	count, changed, err := Apply(obj, out, []Patch{p}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.True(t, changed)
	require.Equal(t, "y", out.Value)
}

// TestBuild_BuildErrorShortCircuits verifies that a build error is returned
// as-is, without ever consulting patchesFrom or attempting to apply any
// patch.
func TestBuild_BuildErrorShortCircuits(t *testing.T) {
	buildErr := errors.New("simulated build failure")
	build := func(_ context.Context) (*applycorev1.PodApplyConfiguration, error) {
		return nil, buildErr
	}
	patchesFrom := func(_ context.Context) []Patch {
		t.Fatal("patchesFrom should not be called when build fails")
		return nil
	}

	wrapped := Build(build, patchesFrom, nil)
	got, err := wrapped(context.Background())
	require.Nil(t, got)
	require.Equal(t, buildErr, err)
}

// TestBuild_NoPatches_ReturnsBuiltObjectUnchanged verifies that Build is a
// pure pass-through -- the exact same object build returned, not a copy --
// when patchesFrom returns no patches.
func TestBuild_NoPatches_ReturnsBuiltObjectUnchanged(t *testing.T) {
	built := newTestPod()
	build := func(_ context.Context) (*applycorev1.PodApplyConfiguration, error) {
		return built, nil
	}
	patchesFrom := func(_ context.Context) []Patch {
		return nil
	}

	wrapped := Build(build, patchesFrom, nil)
	got, err := wrapped(context.Background())
	require.NoError(t, err)
	require.Same(t, built, got)
}

// TestBuild_AppliesPatches verifies that Build applies patchesFrom's patches
// to build's output, returning a distinct object and leaving build's own
// return value unmodified (guarding against an aliasing bug where Build
// might unmarshal the patched encoding back into build's own object,
// silently mutating a value the caller may still hold a reference to).
func TestBuild_AppliesPatches(t *testing.T) {
	built := newTestPod()
	build := func(_ context.Context) (*applycorev1.PodApplyConfiguration, error) {
		return built, nil
	}
	patchesFrom := func(_ context.Context) []Patch {
		return []Patch{{Kind: "Pod", Patch: json.RawMessage(`{"op":"replace","path":"/spec/containers/0/image","value":"app:v2"}`)}}
	}

	wrapped := Build(build, patchesFrom, nil)
	got, err := wrapped(context.Background())
	require.NoError(t, err)
	require.NotSame(t, built, got)
	require.Equal(t, "app:v2", *got.Spec.Containers[0].Image)
	require.Equal(t, "app:v1", *built.Spec.Containers[0].Image, "build's own returned object must not be mutated")
}

// TestBuild_PatchErrorReturnsError verifies that a patch application error
// is surfaced as the decorated function's error, with a zero-value result.
func TestBuild_PatchErrorReturnsError(t *testing.T) {
	build := func(_ context.Context) (*applycorev1.PodApplyConfiguration, error) {
		return newTestPod(), nil
	}
	patchesFrom := func(_ context.Context) []Patch {
		return []Patch{{Kind: "Pod", Patch: json.RawMessage(`{not valid`)}}
	}

	wrapped := Build(build, patchesFrom, nil)
	got, err := wrapped(context.Background())
	require.Error(t, err)
	require.ErrorContains(t, err, "error decoding patch 0")
	require.Nil(t, got)
}

// --- End-to-end removal-semantics test -------------------------------------
//
// The tests below prove the doc.go removal-semantics story: because
// patches.Build's output is exactly what the calling pipeline applies via
// server-side apply under the controller's own field manager, removing a
// patch removes its fields from the next apply, and SSA prunes them from the
// live object in that very same write.

const e2eManagedLabel = "example.com/component"

var e2eServiceGVR = corev1.SchemeGroupVersion.WithResource("services")

// e2eOwner is a typedctx.DefaultingKey rather than a ctxkey.New key for the
// same reason component/managed_test.go's ctxManagedOwner is: ctxkey.Key[V]
// is a zero-size struct{} regardless of V, so two separately allocated
// *ctxkey.Key[V] of the same V (types.NamespacedName here) could collide as
// context keys if this package ever grew a second one.
var e2eOwner = typedctx.WithDefault[types.NamespacedName](types.NamespacedName{})

func waitForE2ESync(t *testing.T, h interface{ WaitForSync(context.Context) bool }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, h.WaitForSync(ctx), "informer did not sync in time")
}

func getE2EService(t *testing.T, client dynamic.Interface, nn types.NamespacedName) *corev1.Service {
	t.Helper()
	u, err := client.Resource(e2eServiceGVR).Namespace(nn.Namespace).Get(context.Background(), nn.Name, metav1.GetOptions{})
	require.NoError(t, err)
	svc := &corev1.Service{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, svc))
	return svc
}

// TestBuild_Managed_RemovingPatchPrunesFieldOnReapply is the end-to-end
// proof: a component.Managed's build function is wrapped with patches.Build using a
// JSON6902 "add" patch (so no real openapi schema is needed -- see the
// SchemaLookup discussion on Apply). The first Ensure applies the patched
// object, and the patched annotation is live on the fake object. The second
// Ensure runs with the patch removed from patchesFrom's source; because the
// built object's hash annotation changes (see component.Managed.Ensure),
// Ensure issues a fresh Resource.Apply under the SAME field manager, and the
// patched annotation -- no longer present in the applied configuration -- is
// pruned from the live object in that single write.
func TestBuild_Managed_RemovingPatchPrunesFieldOnReapply(t *testing.T) {
	conv := resource.Conventions{
		FieldManager:          "patches-test-controller",
		ManagedLabel:          e2eManagedLabel,
		OwnerAnnotationPrefix: "example.com/owned-by-",
	}
	owner := types.NamespacedName{Namespace: "test", Name: "owner"}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	client := clientfake.NewFakeDynamicClient(scheme)

	newObj := func(nn types.NamespacedName) *applycorev1.ServiceApplyConfiguration {
		return applycorev1.Service(nn.Name, nn.Namespace)
	}
	seedResource := resource.New[*corev1.Service](conv, nil, client, e2eServiceGVR, newObj)
	idx := seedResource.OwnerIndex()

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	cache := set.Watch[*corev1.Service](cluster, e2eServiceGVR, informers.WithIndex(idx))
	defer cache.Close()
	waitForE2ESync(t, cache)

	b := resource.New(conv, cache, client, e2eServiceGVR, newObj)

	// activePatches is mutated between the two Ensure calls below to
	// simulate a user removing a patch from whatever source patchesFrom
	// reads from in a real controller (e.g. a CR spec field).
	var activePatches []Patch
	patchesFrom := func(_ context.Context) []Patch { return activePatches }

	innerBuild := func(_ context.Context) (*applycorev1.ServiceApplyConfiguration, error) {
		return applycorev1.Service("test-svc", owner.Namespace).
			WithLabels(map[string]string{e2eManagedLabel: "the-main-service-component"}).
			WithAnnotations(map[string]string{conv.OwnerAnnotationKey(owner): "owned"}).
			WithSpec(applycorev1.ServiceSpec().WithType(corev1.ServiceTypeClusterIP)), nil
	}

	m := component.NewManaged(b, e2eOwner, "example.com/component-hash", Build(innerBuild, patchesFrom, nil)).
		WithSelector(func(_ context.Context) labels.Selector {
			return labels.SelectorFromSet(map[string]string{e2eManagedLabel: "the-main-service-component"})
		})

	runEnsure := func() *queuefake.FakeInterface {
		ctx := e2eOwner.WithValue(context.Background(), owner)
		ctrls := &queuefake.FakeInterface{}
		ctx = queue.NewQueueOperationsCtx().WithValue(ctx, ctrls)
		state.Run(ctx, m.Ensure())
		return ctrls
	}

	// First pass: a 6902 add patch introduces an annotation the base build
	// never sets.
	activePatches = []Patch{{
		Kind:  "*",
		Patch: json.RawMessage(`{"op":"add","path":"/metadata/annotations/user-patched","value":"true"}`),
	}}
	ctrls := runEnsure()
	require.Equal(t, 0, ctrls.RequeueErrCallCount())

	nn := types.NamespacedName{Namespace: owner.Namespace, Name: "test-svc"}
	live := getE2EService(t, client, nn)
	require.Equal(t, "true", live.GetAnnotations()["user-patched"], "patched annotation should be live after the first Ensure")

	// Second pass: the patch is gone. The rebuilt object's hash differs (no
	// "user-patched" annotation in its encoding), so Ensure issues another
	// Resource.Apply under the same field manager -- a single SSA write that
	// must prune the annotation the first write introduced.
	activePatches = nil
	ctrls = runEnsure()
	require.Equal(t, 0, ctrls.RequeueErrCallCount())

	live = getE2EService(t, client, nn)
	_, stillPresent := live.GetAnnotations()["user-patched"]
	require.False(t, stillPresent, "removing the patch must prune the annotation via the single-write SSA re-apply")
	require.Equal(t, "owned", live.GetAnnotations()[conv.OwnerAnnotationKey(owner)], "the base build's own annotation should be unaffected")
}
