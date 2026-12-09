package fake_test

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"

	"github.com/authzed/controller-idioms/client/fake"
)

// With WithAPIServerSemantics, every write gets a new resourceVersion, and a
// write based on an old one is a Conflict, as on a real API server. Two
// writers read the same ConfigMap; the second to write must re-read and try
// again.
func ExampleWithAPIServerSemantics() {
	ctx := context.Background()
	client := fake.NewClient(scheme.Scheme,
		fake.WithAPIServerSemantics(),
		fake.WithObjects(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "settings"},
			Data:       map[string]string{"mode": "fast"},
		}),
	)
	configMaps := client.Resource(configMapsGVR).Namespace("default")

	mine, _ := configMaps.Get(ctx, "settings", metav1.GetOptions{})
	theirs := mine.DeepCopy()
	fmt.Println("read at resourceVersion", mine.GetResourceVersion())

	_ = unstructured.SetNestedField(theirs.Object, "slow", "data", "mode")
	theirs, _ = configMaps.Update(ctx, theirs, metav1.UpdateOptions{})
	fmt.Println("their update stored at resourceVersion", theirs.GetResourceVersion())

	_ = unstructured.SetNestedField(mine.Object, "safe", "data", "mode")
	_, err := configMaps.Update(ctx, mine, metav1.UpdateOptions{})
	fmt.Println("my update conflicts:", apierrors.IsConflict(err))

	// Output:
	// read at resourceVersion 1
	// their update stored at resourceVersion 2
	// my update conflicts: true
}

// A finalizer holds a deleted object: the delete only sets its
// deletionTimestamp. The object goes away when the last finalizer is removed.
func ExampleWithAPIServerSemantics_finalizers() {
	ctx := context.Background()
	client := fake.NewClient(scheme.Scheme,
		fake.WithAPIServerSemantics(),
		fake.WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace:  "default",
			Name:       "settings",
			Finalizers: []string{"example.com/cleanup"},
		}}),
	)
	configMaps := client.Resource(configMapsGVR).Namespace("default")

	_ = configMaps.Delete(ctx, "settings", metav1.DeleteOptions{})
	held, _ := configMaps.Get(ctx, "settings", metav1.GetOptions{})
	fmt.Println("deleting:", held.GetDeletionTimestamp() != nil, "finalizers:", held.GetFinalizers())

	held.SetFinalizers(nil)
	_, _ = configMaps.Update(ctx, held, metav1.UpdateOptions{})
	_, err := configMaps.Get(ctx, "settings", metav1.GetOptions{})
	fmt.Println("gone:", apierrors.IsNotFound(err))

	// Output:
	// deleting: true finalizers: [example.com/cleanup]
	// gone: true
}

// The generation counts spec changes only, and status has its own
// subresource: an Update leaves the stored status alone, and UpdateStatus
// changes nothing else. A controller that compares observedGeneration with
// generation can be tested against this.
func ExampleWithAPIServerSemantics_generation() {
	ctx := context.Background()
	deploymentsGVR := appsv1.SchemeGroupVersion.WithResource("deployments")
	client := fake.NewClient(scheme.Scheme,
		fake.WithAPIServerSemantics(),
		fake.WithObjects(&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web"},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](1)},
		}),
	)
	deployments := client.Resource(deploymentsGVR).Namespace("default")

	web, _ := deployments.Get(ctx, "web", metav1.GetOptions{})
	web.SetLabels(map[string]string{"tier": "frontend"})
	web, _ = deployments.Update(ctx, web, metav1.UpdateOptions{})
	fmt.Println("label change: generation", web.GetGeneration())

	_ = unstructured.SetNestedField(web.Object, int64(3), "spec", "replicas")
	_ = unstructured.SetNestedField(web.Object, int64(3), "status", "readyReplicas")
	web, _ = deployments.Update(ctx, web, metav1.UpdateOptions{})
	ready, _, _ := unstructured.NestedInt64(web.Object, "status", "readyReplicas")
	fmt.Println("spec change: generation", web.GetGeneration(), "readyReplicas", ready)

	_ = unstructured.SetNestedField(web.Object, int64(3), "status", "readyReplicas")
	web, _ = deployments.UpdateStatus(ctx, web, metav1.UpdateOptions{})
	ready, _, _ = unstructured.NestedInt64(web.Object, "status", "readyReplicas")
	fmt.Println("status write: generation", web.GetGeneration(), "readyReplicas", ready)

	// Output:
	// label change: generation 1
	// spec change: generation 2 readyReplicas 0
	// status write: generation 2 readyReplicas 3
}
