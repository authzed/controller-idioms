package remote

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var secretsGVR = corev1.SchemeGroupVersion.WithResource("secrets")

func kubeconfig(t *testing.T, server, token string) []byte {
	t.Helper()
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["c"] = &clientcmdapi.Cluster{Server: server}
	cfg.AuthInfos["u"] = &clientcmdapi.AuthInfo{Token: token}
	cfg.Contexts["x"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
	cfg.CurrentContext = "x"
	b, err := clientcmd.Write(*cfg)
	require.NoError(t, err)
	return b
}

func fakeDialer(t *testing.T) (Dialer, *dynamicfake.FakeDynamicClient, *[]*rest.Config) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	dyn := dynamicfake.NewSimpleDynamicClient(scheme)
	var dialed []*rest.Config
	return func(cfg *rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
		dialed = append(dialed, cfg)
		return dyn, kubefake.NewClientset(), nil
	}, dyn, &dialed
}

func TestFromKubeconfigBuildsClients(t *testing.T) {
	dial, dyn, dialed := fakeDialer(t)
	c, err := FromKubeconfig(t.Context(), kubeconfig(t, "https://remote.example:6443", "t1"), WithDialer(dial))
	require.NoError(t, err)
	require.Same(t, dyn, c.Dynamic)
	require.Same(t, dyn, c.Cluster.Client())
	require.NotNil(t, c.Kube)
	require.Len(t, *dialed, 1)
	require.Equal(t, "https://remote.example:6443", (*dialed)[0].Host)
	require.Equal(t, "t1", (*dialed)[0].BearerToken)
}

// DefaultDialer builds clients without connecting, so this needs no server.
func TestFromKubeconfigNilDialerUsesDefault(t *testing.T) {
	c, err := FromKubeconfig(t.Context(), kubeconfig(t, "https://remote.example:6443", "t1"), WithDialer(nil))
	require.NoError(t, err)
	require.NotNil(t, c.Dynamic)
	require.NotNil(t, c.Kube)
	require.Equal(t, "https://remote.example:6443", c.Config.Host)
}

func TestFromKubeconfigErrors(t *testing.T) {
	okDial, _, _ := fakeDialer(t)
	failDial := func(*rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
		return nil, nil, errors.New("no route")
	}
	failProbe := func(context.Context, Clients) error { return errors.New("forbidden") }

	tests := []struct {
		name       string
		kubeconfig []byte
		dial       Dialer
		probe      Probe
		wantErr    string
	}{
		{name: "garbage", kubeconfig: []byte("{not yaml"), dial: okDial, wantErr: "parse kubeconfig"},
		{name: "empty", kubeconfig: nil, dial: okDial, wantErr: "parse kubeconfig"},
		{name: "dial fails", kubeconfig: kubeconfig(t, "https://r:6443", "t"), dial: failDial, wantErr: "dial"},
		{name: "probe fails", kubeconfig: kubeconfig(t, "https://r:6443", "t"), dial: okDial, probe: failProbe, wantErr: "probe"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := FromKubeconfig(t.Context(), tt.kubeconfig, WithDialer(tt.dial), WithProbe(tt.probe))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// A kubeconfig usually comes from a Secret that users of a custom resource
// can write. Credentials that run a program or read the controller's own
// files would hand them the controller's pod: refused unless allowed.
func TestFromKubeconfigRefusesLocalCredentials(t *testing.T) {
	withAuth := func(t *testing.T, auth *clientcmdapi.AuthInfo) []byte {
		t.Helper()
		cfg := clientcmdapi.NewConfig()
		cfg.Clusters["c"] = &clientcmdapi.Cluster{Server: "https://remote.example:6443"}
		cfg.AuthInfos["u"] = auth
		cfg.Contexts["x"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
		cfg.CurrentContext = "x"
		b, err := clientcmd.Write(*cfg)
		require.NoError(t, err)
		return b
	}
	tests := map[string]*clientcmdapi.AuthInfo{
		"exec plugin":        {Exec: &clientcmdapi.ExecConfig{Command: "/bin/sh", APIVersion: "client.authentication.k8s.io/v1"}},
		"auth provider":      {AuthProvider: &clientcmdapi.AuthProviderConfig{Name: "oidc"}},
		"token file":         {TokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token"}, //nolint:gosec // G101: a file path, not a credential
		"client certificate": {ClientCertificate: "/etc/cert.pem", ClientKey: "/etc/key.pem"},
	}
	for name, auth := range tests {
		t.Run(name, func(t *testing.T) {
			dial, _, dialed := fakeDialer(t)
			_, err := FromKubeconfig(t.Context(), withAuth(t, auth), WithDialer(dial))
			require.ErrorContains(t, err, "parse kubeconfig")
			require.Empty(t, *dialed, "a refused kubeconfig is never dialed")

			// The files and plugins here do not exist, so building the config
			// may still fail; it must not be refused.
			_, err = FromKubeconfig(t.Context(), withAuth(t, auth), WithDialer(dial), AllowLocalCredentials())
			if err != nil {
				require.NotContains(t, err.Error(), "refused", "AllowLocalCredentials permits it")
			}
		})
	}
}

func TestSecretKubeconfig(t *testing.T) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kc", Namespace: "ns"}, Data: map[string][]byte{"value": []byte("data")}}

	b, err := SecretKubeconfig(secret, "value")
	require.NoError(t, err)
	require.Equal(t, []byte("data"), b)

	_, err = SecretKubeconfig(secret, "kubeconfig")
	require.ErrorContains(t, err, `"kubeconfig"`)

	secret.Data["value"] = nil
	_, err = SecretKubeconfig(secret, "value")
	require.ErrorContains(t, err, `"value"`)
}

func TestListProbeUsesLimitOne(t *testing.T) {
	dial, dyn, _ := fakeDialer(t)
	c, err := FromKubeconfig(t.Context(), kubeconfig(t, "https://r:6443", "t"), WithDialer(dial), WithProbe(ListProbe(secretsGVR, "target")))
	require.NoError(t, err)
	require.NotNil(t, c.Dynamic)

	var lists []k8stesting.ListActionImpl
	for _, a := range dyn.Actions() {
		if l, ok := a.(k8stesting.ListActionImpl); ok {
			lists = append(lists, l)
		}
	}
	require.Len(t, lists, 1)
	require.Equal(t, secretsGVR, lists[0].GetResource())
	require.Equal(t, "target", lists[0].GetNamespace())
	require.Equal(t, int64(1), lists[0].ListOptions.Limit)
}

func TestHashChangesWithContent(t *testing.T) {
	a := kubeconfig(t, "https://r:6443", "token-a")
	b := kubeconfig(t, "https://r:6443", "token-b")
	require.NotEqual(t, Hash(a), Hash(b))
	require.Equal(t, Hash(a), Hash(append([]byte(nil), a...)))
}
