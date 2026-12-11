package idiomtest

import (
	"context"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// settlePoll is how often SettleCaches re-checks its caches.
const settlePoll = 2 * time.Millisecond

// SettleCaches blocks until every Cache this Fixture has built holds exactly
// the live objects in its scope, each content-equal to the live copy, or
// until timeout passes, and reports whether the caches settled.
//
// Each poll compares against one live snapshot, so an object being rewritten
// concurrently can be certified while still lagging.
func (f *Fixture) SettleCaches(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if f.cachesSettled() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(settlePoll)
	}
}

func (f *Fixture) cachesSettled() bool {
	for _, h := range f.Caches() {
		live, err := f.liveByKey(h.GVR)
		if err != nil {
			continue
		}
		cachedKeys := make(map[string]bool)
		for _, cached := range h.List() {
			mo, ok := cached.(metav1.Object)
			if !ok {
				continue
			}
			cachedKeys[mo.GetNamespace()+"/"+mo.GetName()] = true
			lu, ok := live[mo.GetNamespace()+"/"+mo.GetName()]
			if !ok {
				return false
			}
			if !sameAsLive(cached, lu) {
				return false
			}
		}
		for key, lu := range live {
			if !cachedKeys[key] && h.Covers(lu) {
				return false
			}
		}
	}
	return true
}

// liveByKey lists gvr live, keyed by namespace/name.
func (f *Fixture) liveByKey(gvr schema.GroupVersionResource) (map[string]*unstructured.Unstructured, error) {
	list, err := f.client.Resource(gvr).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make(map[string]*unstructured.Unstructured, len(list.Items))
	for i := range list.Items {
		item := &list.Items[i]
		out[item.GetNamespace()+"/"+item.GetName()] = item
	}
	return out, nil
}

// sameAsLive converts live to cached's concrete type, as the informer did, and deep-compares.
func sameAsLive(cached runtime.Object, live *unstructured.Unstructured) bool {
	fresh := reflect.New(reflect.TypeOf(cached).Elem()).Interface()
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, fresh); err != nil {
		return false
	}
	return reflect.DeepEqual(cached, fresh)
}
