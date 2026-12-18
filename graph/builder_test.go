package graph_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"

	"github.com/authzed/controller-idioms/adopt"
	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/graph"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/resource"
)

func TestBuilderShared(t *testing.T) {
	convA := resource.Conventions{FieldManager: "a", ManagedLabel: "example.com/managed", OwnerAnnotationPrefix: "a.example.com/owned-by-"}
	convB := resource.Conventions{FieldManager: "b", ManagedLabel: "example.com/managed", OwnerAnnotationPrefix: "b.example.com/owned-by-"}
	ownerX := types.NamespacedName{Namespace: "ns", Name: "x"}
	ownerY := types.NamespacedName{Namespace: "ns", Name: "y"}

	mkSecret := func(ns, name string, ann map[string]string) *corev1.Secret {
		return &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Annotations: ann},
		}
	}
	client := clientfake.NewFakeDynamicClient(newGraphScheme(t),
		mkSecret("ns", "a-owned", map[string]string{convA.OwnerAnnotationKey(ownerX): adopt.Owned}),
		mkSecret("ns", "b-owned", map[string]string{convB.OwnerAnnotationKey(ownerY): adopt.Owned}),
		mkSecret("other", "elsewhere", map[string]string{convA.OwnerAnnotationKey(ownerX): adopt.Owned}),
	)
	set := informers.NewSet()
	cluster := informers.NewCluster(client)

	b := graph.NewBuilder(set, cluster, client, resource.Conventions{OwnerAnnotationPrefix: "unused/"}, informers.WithNamespace("ns"))
	rs := b.Shared[*corev1.Secret, *applycorev1.SecretApplyConfiguration](graphSecretGVR, newGraphSecretPatch, convA, convB)
	require.Len(t, rs, 2)
	require.Same(t, rs[0].Cache(), rs[1].Cache())
	t.Cleanup(rs[0].Cache().Close)
	waitForGraphSync(t, rs[0].Cache())

	names := func(objs []*corev1.Secret, err error) []string {
		require.NoError(t, err)
		out := make([]string, 0, len(objs))
		for _, o := range objs {
			out = append(out, o.Name)
		}
		return out
	}
	require.Equal(t, []string{"a-owned"}, names(rs[0].ByOwnerIndex(ownerX.String())))
	require.Empty(t, names(rs[0].ByOwnerIndex(ownerY.String())))
	require.Equal(t, []string{"b-owned"}, names(rs[1].ByOwnerIndex(ownerY.String())))
	require.Empty(t, names(rs[1].ByOwnerIndex(ownerX.String())))
}
