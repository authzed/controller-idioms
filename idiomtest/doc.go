// Package idiomtest saves a controller's tests from building the same block
// by hand each time: a fake dynamic client, an informers.Set and Cluster
// over it, a fake queue.Interface, an event recorder and a viz.Recorder,
// wired together through one context. Fixture.Run runs a pass and returns
// a Result whose Require* helpers check how the queue ended up.
//
// TestExample_Run in example_test.go is the lead example: one pass that
// ensures a Widget's ConfigMap, checked with RequireDone.
//
// A Fixture is scoped to one logical reconcile scenario: construct one with
// New per scenario, seed it with WithObjects, build any resource.Resource
// values it needs with NewResource, and Run the pipeline under test.
//
//	f := idiomtest.New(t, idiomtest.WithObjects(existingConfigMap))
//
//	svc := f.NewResource[*corev1.Service, *applycorev1.ServiceApplyConfiguration](
//	    conv, corev1.SchemeGroupVersion.WithResource("services"),
//	    func(nn types.NamespacedName) *applycorev1.ServiceApplyConfiguration {
//	        return applycorev1.Service(nn.Name, nn.Namespace)
//	    },
//	)
//
//	m := component.NewManaged(svc, ownerKey, "example.com/component-hash", buildService)
//
//	result := f.Run(
//	    state.Do(func(ctx context.Context) context.Context { return ownerKey.Set(ctx, owner) }),
//	    m.Ensure(),
//	    queue.Done,
//	)
//	result.RequireDone(t)
//
// Queue call counts (Queue) and the recorded pipeline trace (a Result's
// Trace) accumulate across every Run/RunFor call made on one Fixture --
// they are never reset between calls, since one Fixture models one
// reconcile scenario that may span several passes. A Result's Require*
// checks count only the queue calls its own Run made. A test exercising a
// second, independent scenario should build a second Fixture with New
// rather than reuse the first; construction is cheap.
//
// When a Require* helper fails, it logs Trace() -- the Mermaid
// stateDiagram-v2 of every step run on the Fixture so far -- so the failure
// message shows the shape of the pipeline that produced it, not just the
// queue counts that didn't match.
package idiomtest
