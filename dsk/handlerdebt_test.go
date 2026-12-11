//go:build dsk

package dsk

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

// A handler removed after flush credited it for an event, but before the
// informer called it, is never called: the tick must not wait for it. (A
// controller stopped mid-tick removes its handlers from a shared informer.)
// The handler that stays is still waited for.
func TestEngine_RemovedHandlerIsNotWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
		e := newEngine()
		si := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
		inf := wrapInformer(e, "", gvr, "default", nil, si)
		if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{}); err != nil {
			t.Fatal(err)
		}
		removed, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{})
		if err != nil {
			t.Fatal(err)
		}

		cw := NewControlledWatch(t)
		key := newWatchKey("", gvr, "default", nil)
		cw.key = &key
		go func() {
			for range cw.ResultChan() {
			}
		}()
		t.Cleanup(func() { cw.Stop() })
		obj := &unstructured.Unstructured{}
		obj.SetNamespace("default")
		ev := pendingEvent{event: watch.Event{Type: watch.Added, Object: obj}, dest: cw, gvr: gvr}

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- e.flush(ctx, []pendingEvent{ev}) }()
		synctest.Wait()
		if err := inf.RemoveEventHandler(removed); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("flush returned before the handler that stays was called: %v", err)
		default:
		}
		// The handler that stays completes.
		e.handlerDoneCall()
		if err := <-done; err != nil {
			t.Fatalf("flush waited for the removed handler: %v", err)
		}
	})
}

// A handler removed while it is making a credited call has that credit
// dropped once: when the call then returns it takes nothing more off the
// count, so the tick still waits for the other handler's call.
func TestEngine_HandlerRemovedMidCallIsDebitedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
		e := newEngine()
		release := make(chan struct{})
		removed := &trackedHandler{
			eng: e, entry: e.registerHandler("", gvr, "default", nil),
			inner: cache.ResourceEventHandlerFuncs{AddFunc: func(any) { <-release }},
		}
		stays := &trackedHandler{
			eng: e, entry: e.registerHandler("", gvr, "default", nil),
			inner: cache.ResourceEventHandlerFuncs{},
		}

		cw := NewControlledWatch(t)
		key := newWatchKey("", gvr, "default", nil)
		cw.key = &key
		go func() {
			for range cw.ResultChan() {
			}
		}()
		t.Cleanup(func() { cw.Stop() })
		obj := &unstructured.Unstructured{}
		obj.SetNamespace("default")
		ev := pendingEvent{event: watch.Event{Type: watch.Added, Object: obj}, dest: cw, gvr: gvr}

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- e.flush(ctx, []pendingEvent{ev}) }()
		synctest.Wait()

		// The removed handler is mid-call when it is removed, then returns.
		go removed.OnAdd(obj, false)
		synctest.Wait()
		e.unregisterEntry(removed.entry)
		close(release)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("flush returned before the handler that stays was called: %v", err)
		default:
		}
		stays.OnAdd(obj, false)
		if err := <-done; err != nil {
			t.Fatalf("flush: %v", err)
		}
	})
}
