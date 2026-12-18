// Package events records Kubernetes events from a reconcile pass without
// threading an EventRecorder and the reconciled object through every handler.
//
// The recorder and the object travel in the context, set once per pass with
// WithRecorder, the way the queue does (see queue.OperationsContext). Steps
// then report without being handed either:
//
//	state.When(unknownTimeZone, state.Sequence(
//		events.Warning("UnknownTimeZone", "invalid timeZone: %q", tz),
//		queue.Done,
//	))
//
// An event step is a state named after its reason, so a chart of the pass
// shows what users see. Inside a step that goes on working, use Normalf or
// Warningf instead; On points them at a different object.
//
// The example named Example is the place to start.
package events
