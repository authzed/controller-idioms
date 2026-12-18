package remote_test

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/authzed/controller-idioms/remote"
)

// A kubeconfig a user put in a Secret. Its user runs a program to get a
// token, and that program would run inside the controller.
var execKubeconfig = []byte(`
apiVersion: v1
kind: Config
clusters:
- name: prod
  cluster: {server: "https://prod.example:6443"}
users:
- name: deployer
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /tmp/get-token
      interactiveMode: Never
contexts:
- name: prod
  context: {cluster: prod, user: deployer}
current-context: prod
`)

func Example() {
	ctx := context.Background()

	_, err := remote.FromKubeconfig(ctx, execKubeconfig, remote.WithDialer(fakeCluster))
	fmt.Println(err)

	// The controller's own operators wrote this one, so trust it.
	c, err := remote.FromKubeconfig(ctx, execKubeconfig, remote.WithDialer(fakeCluster),
		remote.AllowLocalCredentials())
	fmt.Println("connected to", c.Config.Host, err)

	// Output:
	// parse kubeconfig: user "deployer": exec credential plugin "/tmp/get-token" refused (see AllowLocalCredentials)
	// connected to https://prod.example:6443 <nil>
}

func ExampleHash() {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenants", Name: "prod"},
		Data:       map[string][]byte{"kubeconfig": tokenKubeconfig("token-1")},
	}
	running, _ := remote.SecretKubeconfig(secret, "kubeconfig")

	current, _ := remote.SecretKubeconfig(secret, "kubeconfig")
	fmt.Println("unchanged, reconnect:", remote.Hash(current) != remote.Hash(running))

	secret.Data["kubeconfig"] = tokenKubeconfig("token-2")
	current, _ = remote.SecretKubeconfig(secret, "kubeconfig")
	fmt.Println("rotated, reconnect:", remote.Hash(current) != remote.Hash(running))

	_, err := remote.SecretKubeconfig(secret, "config")
	fmt.Println(err)

	// Output:
	// unchanged, reconnect: false
	// rotated, reconnect: true
	// secret tenants/prod has no kubeconfig under key "config"
}

func ExampleListProbe() {
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")

	// A cluster where the kubeconfig's user may not list secrets.
	forbidden := func(*rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{secrets: "SecretList"})
		dyn.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(secrets.GroupResource(), "", errors.New("access denied"))
		})
		return dyn, kubefake.NewClientset(), nil
	}

	_, err := remote.FromKubeconfig(context.Background(), tokenKubeconfig("token-1"),
		remote.WithDialer(forbidden),
		remote.WithProbe(remote.ListProbe(secrets, "target")))
	fmt.Println(err)

	// Output:
	// probe https://prod.example:6443: secrets is forbidden: access denied
}

// fakeCluster stands in for remote.DefaultDialer, so the examples never
// connect to anything.
func fakeCluster(*rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
	return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), kubefake.NewClientset(), nil
}

// tokenKubeconfig is a kubeconfig whose user signs in with a bearer token.
func tokenKubeconfig(token string) []byte {
	return fmt.Appendf(nil, `
apiVersion: v1
kind: Config
clusters:
- name: prod
  cluster: {server: "https://prod.example:6443"}
users:
- name: deployer
  user: {token: %q}
contexts:
- name: prod
  context: {cluster: prod, user: deployer}
current-context: prod
`, token)
}
