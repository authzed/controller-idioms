package idiomtest_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/component"
	"github.com/authzed/controller-idioms/idiomtest"
	"github.com/authzed/controller-idioms/internal/widget"
	"github.com/authzed/controller-idioms/queue"
	"github.com/authzed/controller-idioms/resource"
	"github.com/authzed/controller-idioms/state"
)

// A Widget owns a ConfigMap of settings. New wires a fake client, informers,
// a queue and an event recorder together; NewResource builds the ConfigMaps'
// Resource over them with its cache synced. Run runs one pass, and
// RequireDone checks that it ended in queue.Done. Had it not, the failure
// would print the chart of the steps the pass took.
func TestExample_Run(t *testing.T) {
	f := idiomtest.New(t)
	settings := settingsFor(f)

	f.Run(forWidget("web"), settings.Ensure(), queue.Done).RequireDone(t)

	cm, err := f.Client().Resource(configMapsGVR).Namespace("default").Get(f.Context(), "web-settings", metav1.GetOptions{})
	require.NoError(t, err)
	mode, _, _ := unstructured.NestedString(cm.Object, "data", "mode")
	require.Equal(t, "fast", mode)
}

// FailNext makes the next matching call through the fake client fail. Here
// the apply of the Widget's settings gets a 503, so Ensure requeues the
// Widget instead of reaching queue.Done. The call after that succeeds.
func TestExample_FailNext(t *testing.T) {
	f := idiomtest.New(t)
	settings := settingsFor(f)

	f.FailNext("patch", "configmaps", apierrors.NewServiceUnavailable("etcd is down"))
	f.Run(forWidget("web"), settings.Ensure(), queue.Done).RequireRequeued(t)
	require.Equal(t, 1, f.Queue().RequeueAPIErrCallCount())

	f.Run(forWidget("web"), settings.Ensure(), queue.Done).RequireDone(t)
}

// Cache gives code that reads an informers.Cache a typed, synced cache over
// the fixture's fake client. A write through the client reaches the cache
// a moment later; SettleCaches waits until every cache matches the client.
func TestExample_Cache(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, widget.AddToScheme(scheme))
	web := widget.New("web")
	web.Namespace = "default"
	f := idiomtest.New(t, idiomtest.WithScheme(scheme), idiomtest.WithObjects(web))

	widgets := f.Cache[*widget.Widget](widget.GVR)
	cached, ok := widgets.Get("default", "web")
	require.True(t, ok)
	require.Equal(t, "web", cached.Name)

	api := widget.New("api")
	api.Namespace = "default"
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(api)
	require.NoError(t, err)
	_, err = f.Client().Resource(widget.GVR).Namespace("default").Create(f.Context(), &unstructured.Unstructured{Object: u}, metav1.CreateOptions{})
	require.NoError(t, err)

	require.True(t, f.SettleCaches(5*time.Second))
	require.Len(t, widgets.List(labels.Everything()), 2)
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
