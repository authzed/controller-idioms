//go:build dsk

package dsk

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// HoldFault returns a FaultBuilder that blocks matching calls until the
// returned release function is called. This is the deterministic alternative
// to DelayFault for DSK tests: because a fault executes on the controller's
// reconcile goroutine, a time.After delay would prevent the current tick from
// completing (the engine waits for all reconciles via doneCh). HoldFault lets
// the test explicitly control when the blocked call unblocks.
//
// Context cancellation unblocks the hold in the transport path (where the
// per-request context is used). In the reactor (fake client) path, client-go
// does not expose the per-request context through the reactor chain, so only
// DSK-level context cancellation (test end) will unblock a held reactor call.
//
//	hold, release := dsk.HoldFault()
//	d.InjectFault(hold.OnVerb("patch"))
//	// ... trigger the operation ...
//	release() // unblock the blocked API call
func HoldFault() (FaultBuilder, func()) {
	ch := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(ch) }) }
	f := &baseFault{
		effectFn: func(ctx context.Context) error {
			select {
			case <-ch:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	return f, release
}

// Fault is a single injectable error condition.
//
// The interface is sealed: build faults with ErrorFault, DelayFault, HoldFault
// or FaultFunc.
type Fault interface {
	// evaluate reports whether the fault fires for the call and, if so, the
	// effect to run. It is called under the faultSet's mutex, so a Times
	// counter is consumed only by a call that matches, and never concurrently.
	evaluate(cluster, verb string, gvr schema.GroupVersionResource, namespace, name, subresource string) (effect func(ctx context.Context) error, fires bool)
}

// FaultFunc returns a Fault that calls f for every action. A non-nil error
// fires the fault and is returned to the caller; nil leaves the call alone.
// f runs under the fault set's lock, so it must be quick and must not call
// back into the DSK.
func FaultFunc(f func(verb string, gvr schema.GroupVersionResource, namespace, name, subresource string) error) Fault {
	return funcFault(f)
}

type funcFault func(verb string, gvr schema.GroupVersionResource, namespace, name, subresource string) error

func (f funcFault) evaluate(_, verb string, gvr schema.GroupVersionResource, namespace, name, subresource string) (func(context.Context) error, bool) {
	err := f(verb, gvr, namespace, name, subresource)
	if err == nil {
		return nil, false
	}
	return func(context.Context) error { return err }, true
}

// FaultHandle is returned by InjectFault; pass to RemoveFault to remove the fault.
type FaultHandle int

// faultEntry pairs a fault with its insertion handle for removal.
type faultEntry struct {
	h FaultHandle
	f Fault
}

// faultSet holds the active faults in insertion order. Methods are safe for
// concurrent use. apply() iterates in reverse (LIFO): the last-injected fault
// fires first when multiple faults match the same call.
type faultSet struct {
	mu     sync.RWMutex
	faults []faultEntry
	next   FaultHandle
}

func newFaultSet() *faultSet {
	return &faultSet{next: 1} // 0 is reserved; a zero FaultHandle is never valid
}

func (fs *faultSet) add(f Fault) FaultHandle {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	h := fs.next
	fs.next++
	fs.faults = append(fs.faults, faultEntry{h: h, f: f})
	return h
}

func (fs *faultSet) remove(h FaultHandle) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	out := fs.faults[:0:0] // defensive: fresh backing array prevents aliasing with old slice
	for _, e := range fs.faults {
		if e.h != h {
			out = append(out, e)
		}
	}
	fs.faults = out
}

func (fs *faultSet) clear() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.faults = nil
}

// apply iterates faults in reverse insertion order (LIFO) and returns the
// first matching fault's effect, or nil if none match.
func (fs *faultSet) apply(ctx context.Context, cluster, verb string, gvr schema.GroupVersionResource, namespace, name, subresource string) error {
	// A write lock: evaluating a fault may consume a Times count.
	fs.mu.Lock()
	var effect func(context.Context) error
	for i := len(fs.faults) - 1; i >= 0; i-- {
		if eff, fires := fs.faults[i].f.evaluate(cluster, verb, gvr, namespace, name, subresource); fires {
			effect = eff
			break
		}
	}
	fs.mu.Unlock()
	if effect != nil {
		return effect(ctx)
	}
	return nil
}

// FaultBuilder constructs a Fault with optional selectors.
type FaultBuilder interface {
	Fault
	OnVerb(verb string) FaultBuilder
	OnResource(gvr schema.GroupVersionResource) FaultBuilder
	OnNamespace(ns string) FaultBuilder
	OnName(name string) FaultBuilder
	// OnSubresource restricts the fault to actions on the given subresource;
	// "" means the main resource. Unset matches any subresource.
	OnSubresource(sub string) FaultBuilder
	// OnCluster restricts the fault to calls through clients wrapped with
	// InCluster(name); "" means unnamed clients. Unset matches any cluster.
	OnCluster(name string) FaultBuilder
	// Times limits the fault to its first n matches.
	Times(n int) FaultBuilder
}

type baseFault struct {
	cluster     string
	hasCluster  bool   // false = match any cluster
	verb        string // empty = match all
	gvr         schema.GroupVersionResource
	hasGVR      bool
	namespace   string // empty = match all
	name        string // empty = match all
	subresource string
	hasSub      bool // false = match any subresource
	limit       int  // valid when fired != nil
	fired       *int // shared by copies of the builder; guarded by faultSet.mu
	effectFn    func(ctx context.Context) error
}

func (b *baseFault) evaluate(cluster, verb string, gvr schema.GroupVersionResource, namespace, name, subresource string) (func(context.Context) error, bool) {
	if b.hasCluster && b.cluster != cluster {
		return nil, false
	}
	if b.verb != "" && b.verb != verb {
		return nil, false
	}
	if b.hasGVR && b.gvr != gvr {
		return nil, false
	}
	if b.namespace != "" && b.namespace != namespace {
		return nil, false
	}
	if b.name != "" && b.name != name {
		return nil, false
	}
	if b.hasSub && b.subresource != subresource {
		return nil, false
	}
	if b.fired != nil {
		if *b.fired >= b.limit {
			return nil, false
		}
		*b.fired++
	}
	return b.effectFn, true
}

func (b *baseFault) OnCluster(name string) FaultBuilder {
	c := *b
	c.cluster = name
	c.hasCluster = true
	return &c
}

// partitionFault fails every call to cluster as a refused connection does.
func partitionFault(cluster string) Fault {
	err := &url.Error{Op: "Get", URL: "https://" + cluster, Err: fmt.Errorf("dsk: cluster %q is partitioned: %w", cluster, syscall.ECONNREFUSED)}
	return ErrorFault(err).OnCluster(cluster)
}

func (b *baseFault) OnSubresource(sub string) FaultBuilder {
	c := *b
	c.subresource = sub
	c.hasSub = true
	return &c
}

func (b *baseFault) Times(n int) FaultBuilder {
	c := *b
	c.limit = n
	c.fired = new(int)
	return &c
}

func (b *baseFault) OnVerb(verb string) FaultBuilder {
	c := *b
	c.verb = verb
	return &c
}

func (b *baseFault) OnResource(gvr schema.GroupVersionResource) FaultBuilder {
	c := *b
	c.gvr = gvr
	c.hasGVR = true
	return &c
}

func (b *baseFault) OnNamespace(ns string) FaultBuilder {
	c := *b
	c.namespace = ns
	return &c
}

func (b *baseFault) OnName(name string) FaultBuilder {
	c := *b
	c.name = name
	return &c
}

// ErrorFault returns an error for all matching calls.
func ErrorFault(err error) FaultBuilder {
	return &baseFault{
		effectFn: func(_ context.Context) error { return err },
	}
}

// DelayFault adds latency to matching calls before forwarding them.
//
// In DSK tests, DelayFault blocks the current tick from completing because
// the engine waits for all reconcile goroutines to finish via the queue
// wrappers. For deterministic hold-and-release behaviour within a tick,
// use HoldFault instead.
func DelayFault(d time.Duration) FaultBuilder {
	return &baseFault{
		effectFn: func(ctx context.Context) error {
			select {
			case <-time.After(d):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
}
