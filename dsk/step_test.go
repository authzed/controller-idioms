//go:build dsk

package dsk_test

import (
	"testing"
	"testing/synctest"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/dsk"
)

var stepSecretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

func stepSecret(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": name, "namespace": "default"},
	}}
}

// openStepWatches opens one watch on ConfigMaps and one on Secrets and drains
// their result channels so Flush deliveries do not block.
func openStepWatches(t *testing.T, d *dsk.DSK) (cmCreate, secCreate func(string)) {
	t.Helper()
	client := d.Dynamic(fake.NewClient(clientgoscheme.Scheme, fake.WithAPIServerSemantics()))
	for _, gvr := range []schema.GroupVersionResource{writePathCmGVR, stepSecretGVR} {
		w, err := client.Resource(gvr).Namespace("default").Watch(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
		go func() {
			for range w.ResultChan() {
			}
		}()
	}
	cmCreate = func(name string) {
		if _, err := client.Resource(writePathCmGVR).Namespace("default").Create(t.Context(), testConfigMap(name), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	secCreate = func(name string) {
		if _, err := client.Resource(stepSecretGVR).Namespace("default").Create(t.Context(), stepSecret(name), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return cmCreate, secCreate
}

func TestBuffer_OrdersByResourceVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		cm, sec := openStepWatches(t, d)
		cm("a")
		sec("b")
		cm("c")

		buf := d.Buffer()
		if len(buf) != 3 {
			t.Fatalf("want 3 buffered events, got %d", len(buf))
		}
		want := []schema.GroupVersionResource{writePathCmGVR, stepSecretGVR, writePathCmGVR}
		for i, pe := range buf {
			if pe.GVR() != want[i] {
				t.Fatalf("event %d: want GVR %v, got %v", i, want[i], pe.GVR())
			}
			if pe.ResourceVersion() == "" {
				t.Fatalf("event %d: empty ResourceVersion", i)
			}
		}
		if buf[0].Watch() != buf[2].Watch() {
			t.Fatalf("both ConfigMap events must share a Watch, got %v and %v", buf[0].Watch(), buf[2].Watch())
		}
		if buf[0].Watch() == buf[1].Watch() {
			t.Fatalf("ConfigMap and Secret events must differ in Watch, both %v", buf[0].Watch())
		}
		d.Tick()
	})
}

func TestStep_DeliversOneEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := dsk.New(t)
		cm, sec := openStepWatches(t, d)
		cm("a")
		sec("b")

		if !d.Step() {
			t.Fatal("first Step: want true")
		}
		rest := d.Buffer()
		if len(rest) != 1 || rest[0].GVR() != stepSecretGVR || rest[0].Type != watch.Added {
			t.Fatalf("after first Step: want the Secret event left, got %v", rest)
		}
		if !d.Step() {
			t.Fatal("second Step: want true")
		}
		if d.Step() {
			t.Fatal("third Step: want false")
		}
	})
}
