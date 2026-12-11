package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/authzed/controller-idioms/informers"
)

// Clients are the connections to one remote cluster.
type Clients struct {
	Config  *rest.Config
	Dynamic dynamic.Interface
	Kube    kubernetes.Interface
	// Cluster wraps Dynamic for informers.Set.Watch. Share it with every
	// child of this remote so their matching watches share informers.
	Cluster *informers.Cluster
}

// Dialer builds the clients for a rest.Config. Tests substitute one that
// returns fakes.
type Dialer func(cfg *rest.Config) (dynamic.Interface, kubernetes.Interface, error)

// DefaultDialer builds real clients for cfg.
func DefaultDialer(cfg *rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	return dyn, kube, nil
}

// Probe checks that a remote is reachable with the credentials given.
type Probe func(ctx context.Context, c Clients) error

// ListProbe lists at most one object of gvr in namespace ("" for all).
func ListProbe(gvr schema.GroupVersionResource, namespace string) Probe {
	return func(ctx context.Context, c Clients) error {
		r := c.Dynamic.Resource(gvr)
		var ri dynamic.ResourceInterface = r
		if namespace != "" {
			ri = r.Namespace(namespace)
		}
		_, err := ri.List(ctx, metav1.ListOptions{Limit: 1})
		return err
	}
}

// Option configures FromKubeconfig.
type Option func(*options)

type options struct {
	dial                  Dialer
	probe                 Probe
	allowLocalCredentials bool
}

// WithDialer sets how FromKubeconfig builds the clients. The default is
// DefaultDialer, and a nil dial keeps it; tests pass one that returns fakes.
func WithDialer(dial Dialer) Option {
	return func(o *options) {
		if dial != nil {
			o.dial = dial
		}
	}
}

// WithProbe makes FromKubeconfig run probe against the new clients, so bad
// credentials or an unreachable server fail when the connection is made. The
// default is no probe.
func WithProbe(probe Probe) Option {
	return func(o *options) { o.probe = probe }
}

// AllowLocalCredentials permits kubeconfig credentials that act in the
// controller's own process: exec plugins and auth providers, which run code,
// and token, client-certificate and client-key files, which read the
// controller's filesystem. Use it only for kubeconfigs that the controller's
// own operators supply, never ones a custom resource's users can write.
func AllowLocalCredentials() Option {
	return func(o *options) { o.allowLocalCredentials = true }
}

// FromKubeconfig parses kubeconfig, dials the remote (with DefaultDialer
// unless WithDialer is given), and, when WithProbe is given, runs the probe
// against it. Each error names the step that failed: parse kubeconfig, dial,
// or probe.
//
// A kubeconfig often comes from a Secret that users of a custom resource can
// write, so by default credentials that act in the controller's own process
// are refused: an exec plugin or auth provider would run in the controller,
// and a token or certificate file could send the controller's own
// credentials to the kubeconfig's server. AllowLocalCredentials permits them.
func FromKubeconfig(ctx context.Context, kubeconfig []byte, opts ...Option) (Clients, error) {
	o := options{dial: DefaultDialer}
	for _, opt := range opts {
		opt(&o)
	}
	if !o.allowLocalCredentials {
		// Checked on the raw kubeconfig: building a rest.Config already
		// reads token and certificate files.
		raw, err := clientcmd.Load(kubeconfig)
		if err != nil {
			return Clients{}, fmt.Errorf("parse kubeconfig: %w", err)
		}
		if err := refuseLocalCredentials(raw); err != nil {
			return Clients{}, fmt.Errorf("parse kubeconfig: %w", err)
		}
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return Clients{}, fmt.Errorf("parse kubeconfig: %w", err)
	}
	dyn, kube, err := o.dial(cfg)
	if err != nil {
		return Clients{}, fmt.Errorf("dial %s: %w", cfg.Host, err)
	}
	c := Clients{Config: cfg, Dynamic: dyn, Kube: kube, Cluster: informers.NewCluster(dyn)}
	if o.probe != nil {
		if err := o.probe(ctx, c); err != nil {
			return Clients{}, fmt.Errorf("probe %s: %w", cfg.Host, err)
		}
	}
	return c, nil
}

// refuseLocalCredentials reports the first credential in cfg that would run
// code in, or read files from, the controller's process. Every user entry is
// checked, not only the current context's, since a kubeconfig can be read
// with any of them.
func refuseLocalCredentials(cfg *clientcmdapi.Config) error {
	for name, auth := range cfg.AuthInfos {
		switch {
		case auth.Exec != nil:
			return fmt.Errorf("user %q: exec credential plugin %q refused (see AllowLocalCredentials)", name, auth.Exec.Command)
		case auth.AuthProvider != nil:
			return fmt.Errorf("user %q: auth provider %q refused (see AllowLocalCredentials)", name, auth.AuthProvider.Name)
		case auth.TokenFile != "":
			return fmt.Errorf("user %q: token file %q refused (see AllowLocalCredentials)", name, auth.TokenFile)
		case auth.ClientCertificate != "" || auth.ClientKey != "":
			return fmt.Errorf("user %q: client certificate or key file refused (see AllowLocalCredentials)", name)
		}
	}
	return nil
}

// SecretKubeconfig returns the kubeconfig stored under key in secret, or an
// error naming the key when it is missing or empty.
func SecretKubeconfig(secret *corev1.Secret, key string) ([]byte, error) {
	b := secret.Data[key]
	if len(b) == 0 {
		return nil, fmt.Errorf("secret %s/%s has no kubeconfig under key %q", secret.Namespace, secret.Name, key)
	}
	return b, nil
}

// Hash is a stable digest of a kubeconfig's bytes. Put it in a child's spec
// so that a rotated kubeconfig changes the spec hash and restarts the child.
func Hash(kubeconfig []byte) string {
	sum := sha256.Sum256(kubeconfig)
	return hex.EncodeToString(sum[:])
}
