//go:build dsk

package dsk

import (
	"time"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
)

// trackedHandler wraps a cache.ResourceEventHandler so that DSK knows when
// each callback invocation has completed. handlerStart/handlerDone bracket
// every On* call, letting flush() wait until all handler goroutines have
// returned before declaring the tick window closed.
//
// On completion the call also pays its registration's credit (engine.paid),
// which flush() set before delivering the triggering event. This ensures
// waitForHandlersIdle blocks until all expected handler invocations are done,
// even when the reflector goroutine hasn't started processing the event yet.
type trackedHandler struct {
	inner cache.ResourceEventHandler
	eng   *engine
	// entry is the handler's registration (nil if untracked): a call pays
	// what flush credited it.
	entry *handlerEntry
}

func (h *trackedHandler) done() {
	h.eng.handlerDone()
	h.eng.paid(h.entry)
}

func (h *trackedHandler) OnAdd(obj any, isInInitialList bool) {
	h.eng.handlerStart()
	defer h.done()
	h.inner.OnAdd(obj, isInInitialList)
}

func (h *trackedHandler) OnUpdate(oldObj, newObj any) {
	h.eng.handlerStart()
	defer h.done()
	h.inner.OnUpdate(oldObj, newObj)
}

func (h *trackedHandler) OnDelete(obj any) {
	h.eng.handlerStart()
	defer h.done()
	h.inner.OnDelete(obj)
}

// compile-time check
var _ cache.ResourceEventHandler = (*trackedHandler)(nil)

// dskSharedIndexInformer wraps cache.SharedIndexInformer to intercept
// AddEventHandler calls, wrapping each handler with trackedHandler and
// registering the handler with the informer's watch selector so flush() can
// credit pendingCalls for the events that informer's watch delivers.
type dskSharedIndexInformer struct {
	cache.SharedIndexInformer
	eng       *engine
	cluster   string
	gvr       schema.GroupVersionResource
	namespace string
	selector  labels.Selector // the informer's watch selector; nil means match-all
}

// dskHandlerRegistration wraps a cache.ResourceEventHandlerRegistration,
// carrying the cluster/gvr/ns/sel needed to call unregisterHandler on removal.
type dskHandlerRegistration struct {
	inner   cache.ResourceEventHandlerRegistration
	eng     *engine
	cluster string
	gvr     schema.GroupVersionResource
	ns      string
	sel     labels.Selector
	entry   *handlerEntry
}

func (r *dskHandlerRegistration) HasSynced() bool { return r.inner.HasSynced() }

func (r *dskHandlerRegistration) HasSyncedChecker() cache.DoneChecker {
	return r.inner.HasSyncedChecker()
}

var _ cache.ResourceEventHandlerRegistration = (*dskHandlerRegistration)(nil)

func (i *dskSharedIndexInformer) addTracked(handler cache.ResourceEventHandler, addFn func(cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error)) (cache.ResourceEventHandlerRegistration, error) {
	entry := i.eng.registerHandler(i.cluster, i.gvr, i.namespace, i.selector)
	reg, err := addFn(&trackedHandler{inner: handler, eng: i.eng, entry: entry})
	if err != nil {
		i.eng.unregisterEntry(entry)
		return nil, err
	}
	return &dskHandlerRegistration{inner: reg, eng: i.eng, cluster: i.cluster, gvr: i.gvr, ns: i.namespace, sel: i.selector, entry: entry}, nil
}

func (i *dskSharedIndexInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return i.addTracked(handler, i.SharedIndexInformer.AddEventHandler)
}

func (i *dskSharedIndexInformer) AddEventHandlerWithResyncPeriod(handler cache.ResourceEventHandler, resyncPeriod time.Duration) (cache.ResourceEventHandlerRegistration, error) {
	return i.addTracked(handler, func(h cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
		return i.SharedIndexInformer.AddEventHandlerWithResyncPeriod(h, resyncPeriod)
	})
}

func (i *dskSharedIndexInformer) AddEventHandlerWithOptions(handler cache.ResourceEventHandler, opts cache.HandlerOptions) (cache.ResourceEventHandlerRegistration, error) {
	return i.addTracked(handler, func(h cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
		return i.SharedIndexInformer.AddEventHandlerWithOptions(h, opts)
	})
}

func (i *dskSharedIndexInformer) RemoveEventHandler(handle cache.ResourceEventHandlerRegistration) error {
	if dskHandle, ok := handle.(*dskHandlerRegistration); ok {
		// Off the informer first, so it makes no more calls; then the calls
		// it still owes are dropped.
		err := i.SharedIndexInformer.RemoveEventHandler(dskHandle.inner)
		i.eng.unregisterEntry(dskHandle.entry)
		return err
	}
	return i.SharedIndexInformer.RemoveEventHandler(handle)
}

// wrapInformer returns inf wrapped so its handlers are tracked by eng under
// the given cluster, gvr, namespace and watch selector.
func wrapInformer(eng *engine, cluster string, gvr schema.GroupVersionResource, namespace string, selector labels.Selector, inf cache.SharedIndexInformer) cache.SharedIndexInformer {
	return &dskSharedIndexInformer{
		SharedIndexInformer: inf,
		eng:                 eng,
		cluster:             cluster,
		gvr:                 gvr,
		namespace:           namespace,
		selector:            selector,
	}
}

// compile-time check
var _ cache.SharedIndexInformer = (*dskSharedIndexInformer)(nil)
