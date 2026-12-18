package idiomtest

import (
	clientgotesting "k8s.io/client-go/testing"
)

// actionsProvider is satisfied by any dynamic.Interface backed by
// k8s.io/client-go/testing.Fake -- including the client client/fake
// constructs, whose embedding promotes Fake.Actions even though the
// wrapper type itself is unexported.
type actionsProvider interface {
	Actions() []clientgotesting.Action
}

// Actions returns every action recorded against f.Client() so far, in call
// order -- reads and writes alike. Actions accumulate across every call
// made through f.Client(), including calls idiomtest itself makes (e.g.
// NewResource's seed lookups), so callers that need a write count for a
// specific span should diff two calls to Actions rather than reading its
// length alone. It fails the test via t.Fatal if some future Client change
// swaps in a fake that doesn't support it.
func (f *Fixture) Actions() []clientgotesting.Action {
	f.t.Helper()
	ap, ok := f.client.(actionsProvider)
	if !ok {
		f.t.Fatalf("idiomtest: fake client %T does not support Actions", f.client)
	}
	return ap.Actions()
}
