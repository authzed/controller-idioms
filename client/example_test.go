package client_test

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/controller-idioms/client"
	"github.com/authzed/controller-idioms/client/fake"
)

var (
	secretsGVR    = corev1.SchemeGroupVersion.WithResource("secrets")
	configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")
)

// A live read through the dynamic client gives back an unstructured object.
// For wraps the client and the resource, and Get returns a *corev1.Secret.
func Example() {
	cluster := fakeClient(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "db-credentials"},
		Data:       map[string][]byte{"k": []byte("v")},
	})

	secrets := client.For[*corev1.Secret](cluster, secretsGVR)
	secret, err := secrets.Get(context.Background(), "default", "db-credentials", metav1.GetOptions{})
	if err != nil {
		return
	}
	fmt.Println("k:", string(secret.Data["k"]))

	// Output:
	// k: v
}

// List with an empty namespace reads across every namespace.
func ExampleTyped_List() {
	cluster := fakeClient(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "blue", Name: "token"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "green", Name: "token"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "green", Name: "tls"}},
	)

	secrets := client.For[*corev1.Secret](cluster, secretsGVR)
	all, err := secrets.List(context.Background(), "", metav1.ListOptions{})
	if err != nil {
		return
	}
	var keys []string
	for _, s := range all {
		keys = append(keys, s.Namespace+"/"+s.Name)
	}
	slices.Sort(keys)
	fmt.Println(keys)

	// Output:
	// [blue/token green/tls green/token]
}

// Apply takes an apply configuration and returns the object the server
// stored, as a *corev1.ConfigMap.
func ExampleTyped_Apply() {
	cluster := fakeClient()

	configMaps := client.For[*corev1.ConfigMap](cluster, configMapsGVR)
	desired := applycorev1.ConfigMap("settings", "default").
		WithData(map[string]string{"mode": "fast"})
	configMap, err := configMaps.Apply(context.Background(), "default", "settings", desired,
		metav1.ApplyOptions{FieldManager: "my-controller"})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("mode:", configMap.Data["mode"])

	// Output:
	// mode: fast
}

// Decode converts an unstructured object you already hold.
func ExampleDecode() {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"namespace": "default", "name": "db-credentials"},
		"stringData": map[string]any{"user": "admin"},
	}}

	secret, err := client.Decode[*corev1.Secret](u)
	if err != nil {
		return
	}
	fmt.Println(secret.Namespace+"/"+secret.Name, secret.StringData["user"])

	// Output:
	// default/db-credentials admin
}

// fakeClient is a fake dynamic client that serves the given objects and
// applies writes as an API server does.
func fakeClient(objs ...runtime.Object) dynamic.Interface {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return fake.NewClient(scheme, fake.WithObjects(objs...), fake.WithAPIServerSemantics())
}
