package modeltest_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/idiomtest"
	"github.com/authzed/controller-idioms/modeltest"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// A Widget owns a ConfigMap of settings. Instead of scripting one scenario,
// Check gets the pass and the ways the cluster can change under it: someone
// deletes the ConfigMap, or strips the hash annotation Ensure compares. rapid
// draws random sequences of those changes. After each one, Check drives the
// pass until it settles and checks Convergence (a pass that writes nothing
// and ends in queue.Done, here within 2 passes), Idempotency (one more pass
// writes nothing) and CacheImmutability (no pass changes a cached object in
// place), then the test's own invariant.
func TestExample_Check(t *testing.T) {
	modeltest.Check(t, modeltest.Config{
		NewFixture: func(t testing.TB) *idiomtest.Fixture { return idiomtest.New(t) },
		Steps: func(f *idiomtest.Fixture) []state.NewStep {
			return []state.NewStep{forWidget("web"), settingsFor(f).Ensure(), queue.Done}
		},
		Operations: map[string]func(modeltest.T, *idiomtest.Fixture){
			"delete-settings": func(t modeltest.T, f *idiomtest.Fixture) {
				err := settings(f).Delete(context.Background(), "web-settings", metav1.DeleteOptions{})
				require.True(t, err == nil || apierrors.IsNotFound(err))
			},
			"strip-hash": func(t modeltest.T, f *idiomtest.Fixture) {
				patch := []byte(`{"metadata":{"annotations":{"example.authzed.com/settings-hash":null}}}`)
				_, err := settings(f).Patch(context.Background(), "web-settings", types.MergePatchType, patch, metav1.PatchOptions{})
				require.True(t, err == nil || apierrors.IsNotFound(err))
			},
		},
		MaxReconcilesToConverge: 2,
		Invariants: []modeltest.Invariant{{
			Name: "web-settings has mode=fast",
			Check: func(f *idiomtest.Fixture) error {
				cm, err := settings(f).Get(context.Background(), "web-settings", metav1.GetOptions{})
				if err != nil {
					return err
				}
				if mode, _, _ := unstructured.NestedString(cm.Object, "data", "mode"); mode != "fast" {
					return fmt.Errorf("mode is %q", mode)
				}
				return nil
			},
		}},
	})
}

// conv is how the widget controller marks the objects it manages.
var conv = resource.Conventions{
	FieldManager:          "widget-controller",
	ManagedLabel:          "example.authzed.com/managed",
	OwnerAnnotationPrefix: "example.authzed.com/owned-by-",
}

// widgetKey holds the Widget a pass is for.
var widgetKey = ctxkey.New[types.NamespacedName]()

// forWidget is the step a controller's pass starts with: which Widget it is for.
func forWidget(name string) state.NewStep {
	return state.Do(func(ctx context.Context) context.Context {
		return widgetKey.Set(ctx, types.NamespacedName{Namespace: "default", Name: name})
	})
}

var configMapsGVR = corev1.SchemeGroupVersion.WithResource("configmaps")

// settings is the fake cluster's ConfigMaps in default, for operations and
// invariants to read and change.
func settings(f *idiomtest.Fixture) dynamic.ResourceInterface {
	return f.Client().Resource(configMapsGVR).Namespace("default")
}

// settingsFor is the ConfigMap of settings a Widget owns, over a Resource
// built by f.
func settingsFor(f *idiomtest.Fixture) *component.Managed[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration] {
	configMaps := f.NewResource[*corev1.ConfigMap, *applycorev1.ConfigMapApplyConfiguration](
		conv, configMapsGVR,
		func(nn types.NamespacedName) *applycorev1.ConfigMapApplyConfiguration {
			return applycorev1.ConfigMap(nn.Name, nn.Namespace)
		},
	)
	return component.NewManaged(configMaps, widgetKey, "example.authzed.com/settings-hash",
		func(ctx context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
			web := widgetKey.MustValue(ctx)
			marks := configMaps.Conventions()
			return applycorev1.ConfigMap(web.Name+"-settings", web.Namespace).
				WithLabels(marks.ManagedLabels()).
				WithAnnotations(map[string]string{marks.OwnerAnnotationKey(web): "owned"}).
				WithData(map[string]string{"mode": "fast"}), nil
		})
}
