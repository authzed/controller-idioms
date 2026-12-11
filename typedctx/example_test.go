package typedctx_test

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"

	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/typedctx"
)

// v1 context keys, as an existing controller declares them.
var (
	ctxSettingsName = typedctx.WithDefault(types.NamespacedName{})
	ctxSettings     = typedctx.WithDefault[*corev1.ConfigMap](nil)
)

// v2 steps read a key through MustValue, which a v1 key already has, so
// ctxSettingsName goes to resource.Fetch as it is. A step that stores a
// value takes a key with Set; AsCtxKey gives a v1 key one, so Fetch can
// fill ctxSettings and the v1 code that reads it does not change.
func ExampleAsCtxKey() {
	settings := watchConfigMaps(&corev1.ConfigMap{
		Namespace: "default", Name: "web-settings",
		Data: map[string]string{"mode": "fast"},
	})
	defer settings.Cache().Close()

	pass := state.Sequence(
		resource.Fetch(settings, ctxSettingsName, typedctx.AsCtxKey(ctxSettings)),
		state.Do(func(ctx context.Context) context.Context {
			fmt.Println("mode:", ctxSettings.MustValue(ctx).Data["mode"])
			return ctx
		}),
	)

	ctx := ctxSettingsName.WithValue(context.Background(),
		types.NamespacedName{Namespace: "default", Name: "web-settings"})
	state.Run(ctx, pass)

	// Output:
	// mode: fast
}

// A state.Parallel branch cannot return a context to the steps after it.
// BoxStep puts an empty box in the context first; a branch then fills the
// box, and the steps after the Parallel read what it put there.
func ExampleBoxedKey_BoxStep() {
	ctxReady := typedctx.Boxed(false)

	pass := state.Sequence(
		ctxReady.BoxStep(),
		state.Parallel(
			state.Do(func(ctx context.Context) context.Context {
				return ctxReady.WithValue(ctx, true)
			}),
		),
		state.Do(func(ctx context.Context) context.Context {
			fmt.Println("ready:", ctxReady.Value(ctx))
			return ctx
		}),
	)
	state.Run(context.Background(), pass)

	// Output:
	// ready: true
}

var configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

// watchConfigMaps is a Resource over a synced cache of a fake cluster
// serving objs. The caller closes its Cache.
func watchConfigMaps(objs ...runtime.Object) *resource.Resource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration] {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	cluster := fake.NewClient(scheme, fake.WithObjects(objs...))
	cache := informers.NewSet().Watch[*corev1.ConfigMap](informers.NewCluster(cluster), configMapsGVR)
	cache.WaitForSync(context.Background())
	return resource.New(resource.Conventions{FieldManager: "widget-controller"}, cache, cluster, configMapsGVR,
		func(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
			return applycorev1.ConfigMap(nn.Name, nn.Namespace)
		})
}
