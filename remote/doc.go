// Package remote connects a controller to another cluster from a kubeconfig,
// typically one stored in a Secret that a custom resource names, without
// letting that kubeconfig run code in the controller's process or use the
// controller's own credential files.
//
// The package example shows the default: a kubeconfig whose user runs an
// exec plugin is refused, with an error that names the plugin, and the same
// kubeconfig is accepted once AllowLocalCredentials is given.
//
// FromKubeconfig parses the kubeconfig, dials the cluster (DefaultDialer
// unless WithDialer is given; tests pass a fake), and, when WithProbe is
// given, runs a Probe such as ListProbe, so that bad credentials or an
// unreachable server fail when the connection is made rather than on the
// first reconcile. Its error names the step that failed.
//
// A kubeconfig a custom resource names can be written by that resource's
// users, so FromKubeconfig refuses credentials that act in the controller's
// own process (exec plugins, auth providers, token and certificate files)
// unless AllowLocalCredentials is given.
//
// What it does not protect against: a cluster's certificate-authority file
// path is still read, so a kubeconfig can make the controller read a CA
// bundle from its own filesystem. The server URL and proxy-url are not
// restricted, so a kubeconfig can point the controller at an in-cluster
// service or a cloud metadata endpoint. Callers that need those limits must
// check the kubeconfig themselves.
//
// Build Clients once per remote cluster and share them: every child
// controller of that remote watches through the same Clients.Cluster, so
// their matching watches share informers (see informers.Set.Scope).
//
// A remote cluster is the usual reason to run a child controller per owner
// with spawn.Children. Include Hash(kubeconfig) in the child's spec: a
// rotated kubeconfig then changes the spec hash, and spawn.Children restarts
// the child on the new credentials.
package remote
