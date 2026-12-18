//go:build dsk

package dsk_test

import (
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/controller-idioms/client/fake"
	dsk "github.com/authzed/controller-idioms/dsk"
)

var deplGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

func TestFault_ErrorMatchingVerb(t *testing.T) {
	d := dsk.New(t)
	d.InjectFault(
		dsk.ErrorFault(errors.New("simulated error")).OnVerb("patch"),
	)
	underlying := fake.NewClient(runtime.NewScheme())
	client := d.Dynamic(underlying)

	ctx := t.Context()
	_, err := client.Resource(deplGVR).Namespace("default").Patch(
		ctx, "foo", types.MergePatchType, []byte(`{}`), metav1.PatchOptions{},
	)
	if err == nil || err.Error() != "simulated error" {
		t.Fatalf("expected simulated error, got %v", err)
	}
}

func TestFault_DoesNotMatchDifferentVerb(t *testing.T) {
	d := dsk.New(t)
	d.InjectFault(
		dsk.ErrorFault(errors.New("simulated error")).OnVerb("patch"),
	)
	underlying := fake.NewClient(runtime.NewScheme())
	client := d.Dynamic(underlying)

	ctx := t.Context()
	// GET should not be faulted; the fake returns "not found" for a missing resource.
	_, err := client.Resource(deplGVR).Namespace("default").Get(ctx, "foo", metav1.GetOptions{})
	if err == nil {
		t.Fatal("expected not-found error from fake")
	}
	if err.Error() == "simulated error" {
		t.Fatal("fault should not apply to get verb")
	}
}

func TestFault_DelayAddsLatency(t *testing.T) {
	d := dsk.New(t)
	d.InjectFault(
		dsk.DelayFault(50 * time.Millisecond).OnVerb("get"),
	)
	underlying := fake.NewClient(runtime.NewScheme())
	client := d.Dynamic(underlying)

	ctx := t.Context()
	start := time.Now()
	_, _ = client.Resource(deplGVR).Namespace("default").Get(ctx, "foo", metav1.GetOptions{})
	elapsed := time.Since(start)
	if elapsed < 50*time.Millisecond {
		t.Fatalf("expected delay >= 50ms, got %v", elapsed)
	}
}

func TestFault_HoldBlocksUntilRelease(t *testing.T) {
	d := dsk.New(t)
	hold, release := dsk.HoldFault()
	d.InjectFault(hold.OnVerb("get"))
	underlying := fake.NewClient(runtime.NewScheme())
	client := d.Dynamic(underlying)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = client.Resource(deplGVR).Namespace("default").Get(t.Context(), "foo", metav1.GetOptions{})
	}()

	// Verify the call is blocked. synctest is not usable here: the hold fault
	// blocks in a channel select, and release() (which unblocks it) is called
	// from within the same scope, making the channel signable from the bubble —
	// preventing synctest from considering the goroutine durably blocked.
	select {
	case <-done:
		t.Fatal("expected call to be blocked before release")
	case <-time.After(20 * time.Millisecond):
	}

	release()

	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("call did not unblock after release")
	}
}

func TestFault_HoldReleaseIdempotent(_ *testing.T) {
	_, release := dsk.HoldFault()
	// Calling release multiple times must not panic.
	release()
	release()
	release()
}

func TestFault_WithFaultsOption(t *testing.T) {
	underlying := fake.NewClient(runtime.NewScheme())
	d := dsk.New(t, dsk.WithFaults(
		dsk.ErrorFault(errors.New("option error")).OnVerb("get"),
	))
	client := d.Dynamic(underlying)

	ctx := t.Context()
	_, err := client.Resource(deplGVR).Namespace("default").Get(ctx, "foo", metav1.GetOptions{})
	if err == nil || err.Error() != "option error" {
		t.Fatalf("expected option error, got %v", err)
	}
}

func TestFault_RemoveStopsFault(t *testing.T) {
	d := dsk.New(t)
	h := d.InjectFault(
		dsk.ErrorFault(errors.New("simulated error")).OnVerb("get"),
	)
	d.RemoveFault(h)

	underlying := fake.NewClient(runtime.NewScheme())
	client := d.Dynamic(underlying)

	ctx := t.Context()
	_, err := client.Resource(deplGVR).Namespace("default").Get(ctx, "foo", metav1.GetOptions{})
	if err != nil && err.Error() == "simulated error" {
		t.Fatal("fault should not apply after removal")
	}
}

func TestFault_RemoveMiddleElement(t *testing.T) {
	d := dsk.New(t)
	underlying := fake.NewClient(runtime.NewScheme())
	client := d.Dynamic(underlying)
	ctx := t.Context()

	// Inject three faults, all matching "get".
	d.InjectFault(dsk.ErrorFault(errors.New("first fault")).OnVerb("get"))
	h2 := d.InjectFault(dsk.ErrorFault(errors.New("second fault")).OnVerb("get"))
	d.InjectFault(dsk.ErrorFault(errors.New("third fault")).OnVerb("get"))

	// Remove the middle fault.
	d.RemoveFault(h2)

	// Third (last remaining) fault should fire first.
	_, err := client.Resource(deplGVR).Namespace("default").Get(ctx, "foo", metav1.GetOptions{})
	if err == nil || err.Error() != "third fault" {
		t.Fatalf("expected third fault after removing second, got: %v", err)
	}

	// Remove third fault.
	d.ClearFaults()
	d.InjectFault(dsk.ErrorFault(errors.New("first fault")).OnVerb("get"))

	// Only first fault remains; it should fire.
	_, err = client.Resource(deplGVR).Namespace("default").Get(ctx, "foo", metav1.GetOptions{})
	if err == nil || err.Error() != "first fault" {
		t.Fatalf("expected first fault after clearing, got: %v", err)
	}
}

func TestFault_LIFOOrdering(t *testing.T) {
	d := dsk.New(t)
	underlying := fake.NewClient(runtime.NewScheme())
	client := d.Dynamic(underlying)

	// Inject two faults that both match "get" on any resource.
	d.InjectFault(dsk.ErrorFault(errors.New("first fault")).OnVerb("get"))
	d.InjectFault(dsk.ErrorFault(errors.New("second fault")).OnVerb("get"))

	// The second (last-injected) fault should fire first (LIFO).
	ctx := t.Context()
	_, err := client.Resource(deplGVR).Namespace("default").Get(ctx, "foo", metav1.GetOptions{})
	if err == nil || err.Error() != "second fault" {
		t.Fatalf("expected last-injected fault to fire first, got: %v", err)
	}
}

func faultTestObject(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": name, "namespace": "default"},
	}}
}

func TestFault_OnSubresourceStatusOnly(t *testing.T) {
	d := dsk.New(t)
	client := d.Dynamic(fake.NewClient(runtime.NewScheme()))
	ctx := t.Context()
	res := client.Resource(deplGVR).Namespace("default")

	obj, err := res.Create(ctx, faultTestObject("foo"), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d.InjectFault(dsk.ErrorFault(errors.New("status boom")).OnVerb("update").OnSubresource("status"))

	if _, err := res.UpdateStatus(ctx, obj, metav1.UpdateOptions{}); err == nil || err.Error() != "status boom" {
		t.Fatalf("expected status fault, got %v", err)
	}
	if _, err := res.Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("main-resource update should not fault: %v", err)
	}
}

func TestFault_OnSubresourceEmptyMeansMainResource(t *testing.T) {
	d := dsk.New(t)
	client := d.Dynamic(fake.NewClient(runtime.NewScheme()))
	ctx := t.Context()
	res := client.Resource(deplGVR).Namespace("default")

	obj, err := res.Create(ctx, faultTestObject("foo"), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d.InjectFault(dsk.ErrorFault(errors.New("main boom")).OnVerb("update").OnSubresource(""))

	if _, err := res.Update(ctx, obj, metav1.UpdateOptions{}); err == nil {
		t.Fatal("expected main-resource update to fault")
	}
	if _, err := res.UpdateStatus(ctx, obj, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("status update should not fault: %v", err)
	}
}

func TestFault_TimesOne(t *testing.T) {
	d := dsk.New(t)
	client := d.Dynamic(fake.NewClient(runtime.NewScheme()))
	ctx := t.Context()
	res := client.Resource(deplGVR).Namespace("default")
	d.InjectFault(dsk.ErrorFault(errors.New("once")).OnVerb("create").Times(1))

	if _, err := res.Create(ctx, faultTestObject("a"), metav1.CreateOptions{}); err == nil {
		t.Fatal("first create should fail")
	}
	if _, err := res.Create(ctx, faultTestObject("a"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("second create should succeed: %v", err)
	}
}

func TestFault_TimesIgnoresNonMatches(t *testing.T) {
	d := dsk.New(t)
	client := d.Dynamic(fake.NewClient(runtime.NewScheme()))
	ctx := t.Context()
	res := client.Resource(deplGVR).Namespace("default")
	d.InjectFault(dsk.ErrorFault(errors.New("once")).OnVerb("create").Times(1))

	// A get does not match and must not consume the count.
	_, _ = res.Get(ctx, "nope", metav1.GetOptions{})
	if _, err := res.Create(ctx, faultTestObject("a"), metav1.CreateOptions{}); err == nil {
		t.Fatal("first create should still fail")
	}
}

func TestFaultFunc_Custom(t *testing.T) {
	d := dsk.New(t)
	client := d.Dynamic(fake.NewClient(runtime.NewScheme()))
	ctx := t.Context()
	res := client.Resource(deplGVR).Namespace("default")
	if _, err := res.Create(ctx, faultTestObject("x"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := res.Create(ctx, faultTestObject("y"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("x is broken")
	d.InjectFault(dsk.FaultFunc(func(verb string, _ schema.GroupVersionResource, _, name, _ string) error {
		if verb == "get" && name == "x" {
			return boom
		}
		return nil
	}))

	if _, err := res.Get(ctx, "x", metav1.GetOptions{}); !errors.Is(err, boom) {
		t.Fatalf("expected boom for x, got %v", err)
	}
	if _, err := res.Get(ctx, "y", metav1.GetOptions{}); err != nil {
		t.Fatalf("y should not fault: %v", err)
	}
}
