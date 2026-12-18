package informers_test

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/typed"
)

var secretsGVR = corev1.SchemeGroupVersion.WithResource("secrets")

// Two controllers watch the same Secrets without agreeing on a key: asking
// for the same thing is enough to share one informer. Each gets its own
// typed Cache, and Get returns a *corev1.Secret.
func Example() {
	cluster := informers.NewCluster(fakeClient(
		&corev1.Secret{Namespace: "default", Name: "db-credentials", Labels: map[string]string{"app": "db"}, Data: map[string][]byte{"username": []byte("admin")}},
	))
	set := informers.NewSet()
	dbSecrets := labels.SelectorFromSet(labels.Set{"app": "db"})

	backups := set.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithSelector(dbSecrets))
	defer backups.Close()
	rotation := set.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithSelector(dbSecrets))
	defer rotation.Close()

	watches := set.Watches()
	fmt.Println("informers:", len(watches), "holders:", watches[0].Holders)

	if !rotation.WaitForSync(context.Background()) {
		return
	}
	secret, _ := rotation.Get("default", "db-credentials")
	fmt.Println("username:", string(secret.Data["username"]))

	// Output:
	// informers: 1 holders: 2
	// username: admin
}

// An Index names a lookup over typed objects. Here, Secrets are indexed by
// the name of the object that owns them, so a controller can find every
// Secret its Widget owns without listing them all.
func ExampleIndex() {
	byOwner := informers.Index[*corev1.Secret]{
		Name: "by-owner",
		Fn: func(s *corev1.Secret) []string {
			if owner := metav1.GetControllerOf(s); owner != nil {
				return []string{owner.Name}
			}
			return nil
		},
	}

	cluster := informers.NewCluster(fakeClient(
		ownedSecret("web-tls", "web"),
		ownedSecret("web-token", "web"),
		ownedSecret("api-tls", "api"),
	))
	secrets := informers.NewSet().Watch[*corev1.Secret](cluster, secretsGVR, informers.WithIndex(byOwner))
	defer secrets.Close()
	if !secrets.WaitForSync(context.Background()) {
		return
	}

	owned, _ := secrets.ByIndex(byOwner, "web")
	fmt.Println(names(owned))

	// Output:
	// [default/web-tls default/web-token]
}

// AddIndex adds an index to a Cache that is already running, such as one
// shared with another controller that didn't ask for it.
func ExampleCache_AddIndex() {
	byType := informers.Index[*corev1.Secret]{
		Name: "by-type",
		Fn:   func(s *corev1.Secret) []string { return []string{string(s.Type)} },
	}

	cluster := informers.NewCluster(fakeClient(
		&corev1.Secret{Namespace: "default", Name: "web-tls", Type: corev1.SecretTypeTLS},
		&corev1.Secret{Namespace: "default", Name: "settings", Type: corev1.SecretTypeOpaque},
	))
	secrets := informers.NewSet().Watch[*corev1.Secret](cluster, secretsGVR)
	defer secrets.Close()
	if !secrets.WaitForSync(context.Background()) {
		return
	}

	if err := secrets.AddIndex(byType); err != nil {
		return
	}
	tls, _ := secrets.ByIndex(byType, string(corev1.SecretTypeTLS))
	fmt.Println(names(tls))

	// Output:
	// [default/web-tls]
}

// A child controller watches through a Scope of its parent's Set. Its
// Watch of the parent's Secrets reuses the parent's informer; closing the
// scope closes only the child's Caches, and the parent keeps reading.
func ExampleSet_Scope() {
	cluster := informers.NewCluster(fakeClient(
		&corev1.Secret{Namespace: "default", Name: "db-credentials"},
		&corev1.Secret{Namespace: "billing", Name: "stripe-key"},
	))
	parent := informers.NewSet()
	secrets := parent.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithNamespace("default"))
	defer secrets.Close()

	child := parent.Scope()
	child.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithNamespace("default"))
	child.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithNamespace("billing"))
	fmt.Println("running:", holders(parent))

	child.Close()
	fmt.Println("stopped:", holders(parent))

	if !secrets.WaitForSync(context.Background()) {
		return
	}
	_, ok := secrets.Get("default", "db-credentials")
	fmt.Println("parent still reads:", ok)

	// Output:
	// running: [billing:1 default:2]
	// stopped: [default:1]
	// parent still reads: true
}

// One Cache can read several namespaces. Each namespace has its own
// informer, shared with any other watch of that namespace.
func ExampleWithNamespaces() {
	cluster := informers.NewCluster(fakeClient(
		&corev1.Secret{Namespace: "default", Name: "db-credentials"},
		&corev1.Secret{Namespace: "billing", Name: "stripe-key"},
		&corev1.Secret{Namespace: "kube-system", Name: "bootstrap-token"},
	))
	set := informers.NewSet()
	secrets := set.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithNamespaces("default", "billing"))
	defer secrets.Close()
	if !secrets.WaitForSync(context.Background()) {
		return
	}

	fmt.Println("informers:", len(set.Watches()))
	fmt.Println(names(secrets.List(labels.Everything())))

	// Output:
	// informers: 2
	// [billing/stripe-key default/db-credentials]
}

// Covers says whether an object is in a Cache's namespaces and matches its
// selector: whether the Cache can answer for that object at all.
func ExampleCache_Covers() {
	cluster := informers.NewCluster(fakeClient())
	dbSecrets := informers.NewSet().Watch[*corev1.Secret](cluster, secretsGVR,
		informers.WithNamespace("default"),
		informers.WithSelector(labels.SelectorFromSet(labels.Set{"app": "db"})),
	)
	defer dbSecrets.Close()

	for _, s := range []*corev1.Secret{
		{Namespace: "default", Name: "db-credentials", Labels: map[string]string{"app": "db"}},
		{Namespace: "default", Name: "web-tls", Labels: map[string]string{"app": "web"}},
		{Namespace: "billing", Name: "db-credentials", Labels: map[string]string{"app": "db"}},
	} {
		fmt.Printf("%s/%s: %v\n", s.Namespace, s.Name, dbSecrets.Covers(s))
	}

	// Output:
	// default/db-credentials: true
	// default/web-tls: false
	// billing/db-credentials: false
}

// A handler added through a Cache receives typed objects: here, a
// *corev1.Secret for each Secret already in the cluster.
func ExampleCache_AddEventHandler() {
	cluster := informers.NewCluster(fakeClient(
		&corev1.Secret{Namespace: "default", Name: "db-credentials"},
		&corev1.Secret{Namespace: "default", Name: "web-tls"},
	))
	secrets := informers.NewSet().Watch[*corev1.Secret](cluster, secretsGVR)
	defer secrets.Close()

	added := make(chan string, 2)
	_, err := secrets.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			s := obj.(*corev1.Secret)
			added <- s.Namespace + "/" + s.Name
		},
	})
	if err != nil {
		return
	}

	seen := []string{<-added, <-added}
	slices.Sort(seen)
	fmt.Println(seen)

	// Output:
	// [default/db-credentials default/web-tls]
}

// A wrapper sees each informer a Set creates, once, before it starts: the
// place to add metrics or logging to every watch in a program. Two Watches
// of the same tuple share one informer; a different resync is a different
// tuple, so it gets another.
func ExampleWithInformerWrapper() {
	logNew := func(_ dynamic.Interface, gvr schema.GroupVersionResource, namespace string, _ labels.Selector, informer cache.SharedIndexInformer) cache.SharedIndexInformer {
		fmt.Printf("new informer: %s in %s\n", gvr.Resource, namespace)
		return informer
	}

	cluster := informers.NewCluster(fakeClient())
	set := informers.NewSet(informers.WithInformerWrapper(logNew))

	a := set.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithNamespace("default"))
	defer a.Close()
	b := set.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithNamespace("default"))
	defer b.Close()
	c := set.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithNamespace("default"), informers.WithResync(time.Hour))
	defer c.Close()

	fmt.Println("a and b share:", a.Informer() == b.Informer())
	fmt.Println("a and c share:", a.Informer() == c.Informer())

	// Output:
	// new informer: secrets in default
	// new informer: secrets in default
	// a and b share: true
	// a and c share: false
}

// A v1 controller already runs its informers through a typed.Registry.
// FromRegistry reads one of them as a typed Cache, so v2 code can use the
// Cache API before the controller moves its informers to a Set. The
// registry still owns the informer: closing the Cache does not stop it.
func ExampleFromRegistry() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// v1: the registry and factory the controller already has.
	registry := typed.NewRegistry()
	factoryKey := typed.NewFactoryKey("widget-controller", "local", "secrets")
	factory := registry.MustNewFilteredDynamicSharedInformerFactory(factoryKey, fakeClient(
		&corev1.Secret{Namespace: "default", Name: "db-credentials", Data: map[string][]byte{"username": []byte("admin")}},
	), 0, metav1.NamespaceAll, nil)
	factory.ForResource(secretsGVR)
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	// v2: the same informer, read as a Cache of *corev1.Secret.
	secrets, err := informers.FromRegistry[*corev1.Secret](registry, typed.NewRegistryKey(factoryKey, secretsGVR))
	if err != nil {
		fmt.Println(err)
		return
	}
	defer secrets.Close()

	secret, _ := secrets.Get("default", "db-credentials")
	fmt.Println("username:", string(secret.Data["username"]))

	// Output:
	// username: admin
}

// fakeClient is a dynamic client serving objs, standing in for a real
// cluster's.
func fakeClient(objs ...runtime.Object) dynamic.Interface {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return fake.NewSimpleDynamicClient(scheme, objs...)
}

// ownedSecret is a Secret in default owned by the Widget named owner.
func ownedSecret(name, owner string) *corev1.Secret {
	return &corev1.Secret{
		Namespace:       "default",
		Name:            name,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "example.authzed.com/v1", Kind: "Widget", Name: owner, Controller: new(true)}},
	}
}

// names returns the sorted namespace/name of each object.
func names[K metav1.Object](objs []K) []string {
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		out = append(out, o.GetNamespace()+"/"+o.GetName())
	}
	slices.Sort(out)
	return out
}

// holders returns the sorted namespace:holders of each watch in s.
func holders(s *informers.Set) []string {
	watches := s.Watches()
	out := make([]string, 0, len(watches))
	for _, w := range watches {
		out = append(out, fmt.Sprintf("%s:%d", w.Namespace, w.Holders))
	}
	slices.Sort(out)
	return out
}
