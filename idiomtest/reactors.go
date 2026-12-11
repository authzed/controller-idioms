package idiomtest

import (
	"sync/atomic"

	"k8s.io/apimachinery/pkg/runtime"
	clientgotesting "k8s.io/client-go/testing"
)

// reactorPrepender is satisfied by any dynamic.Interface backed by
// k8s.io/client-go/testing.Fake -- including the client client/fake
// constructs, whose embedding promotes Fake.PrependReactor even though the
// wrapper type itself is unexported.
type reactorPrepender interface {
	PrependReactor(verb, resource string, reaction clientgotesting.ReactionFunc)
}

// requireReactorPrepender asserts f.client against reactorPrepender,
// failing the test with a descriptive message if some future Client change
// swaps in a fake that doesn't support it.
func (f *Fixture) requireReactorPrepender() reactorPrepender {
	f.t.Helper()
	rp, ok := f.client.(reactorPrepender)
	if !ok {
		f.t.Fatalf("idiomtest: fake client %T does not support PrependReactor", f.client)
	}
	return rp
}

// FailNext arranges for the next call matching verb and resource (e.g.
// "delete", "configmaps") through f.Client() to fail with err, then reverts
// to the fake client's normal behavior for every subsequent call.
func (f *Fixture) FailNext(verb, resource string, err error) {
	f.t.Helper()
	rp := f.requireReactorPrepender()

	var fired atomic.Bool
	rp.PrependReactor(verb, resource, func(clientgotesting.Action) (bool, runtime.Object, error) {
		if !fired.CompareAndSwap(false, true) {
			return false, nil, nil
		}
		return true, nil, err
	})
}

// Fail arranges for every call matching verb and resource through
// f.Client() to fail with err, until the returned cancel func is called.
func (f *Fixture) Fail(verb, resource string, err error) func() {
	f.t.Helper()
	rp := f.requireReactorPrepender()

	var cancelled atomic.Bool
	rp.PrependReactor(verb, resource, func(clientgotesting.Action) (bool, runtime.Object, error) {
		if cancelled.Load() {
			return false, nil, nil
		}
		return true, nil, err
	})
	return func() { cancelled.Store(true) }
}
