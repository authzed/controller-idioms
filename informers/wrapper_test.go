package informers

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

type wrapCall struct {
	gvr      schema.GroupVersionResource
	ns       string
	selector labels.Selector
}

func TestSetInformerWrapperCalledOncePerEntry(t *testing.T) {
	var calls []wrapCall
	set := NewSet(WithInformerWrapper(func(_ dynamic.Interface, gvr schema.GroupVersionResource, ns string, sel labels.Selector, inf cache.SharedIndexInformer) cache.SharedIndexInformer {
		calls = append(calls, wrapCall{gvr, ns, sel})
		return inf
	}))
	cluster := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))

	h1 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer h1.Close()
	h2 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer h2.Close()
	require.Len(t, calls, 1)
	require.Equal(t, configMapGVR, calls[0].gvr)
	require.Empty(t, calls[0].ns)
	require.Equal(t, labels.Everything().String(), calls[0].selector.String())

	sel, err := labels.Parse("app=widget")
	require.NoError(t, err)
	h3 := set.Watch[*corev1.ConfigMap](cluster, configMapGVR, WithNamespace("other-ns"), WithSelector(sel))
	defer h3.Close()
	require.Len(t, calls, 2)
	require.Equal(t, "other-ns", calls[1].ns)
	require.Equal(t, "app=widget", calls[1].selector.String())
}

type countingInformer struct {
	cache.SharedIndexInformer
	adds *atomic.Int32
}

func (c countingInformer) AddEventHandler(h cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	c.adds.Add(1)
	return c.SharedIndexInformer.AddEventHandler(h)
}

func TestSetInformerWrapperSeesHandlers(t *testing.T) {
	var adds atomic.Int32
	set := NewSet(WithInformerWrapper(func(_ dynamic.Interface, _ schema.GroupVersionResource, _ string, _ labels.Selector, inf cache.SharedIndexInformer) cache.SharedIndexInformer {
		return countingInformer{SharedIndexInformer: inf, adds: &adds}
	}))
	cluster := NewCluster(fake.NewSimpleDynamicClient(newTestScheme(t)))

	c := set.Watch[*corev1.ConfigMap](cluster, configMapGVR)
	defer c.Close()
	_, err := c.AddEventHandler(cache.ResourceEventHandlerFuncs{})
	require.NoError(t, err)
	require.EqualValues(t, 1, adds.Load())
}
