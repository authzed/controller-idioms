// Package viz shows which states a controller's passes actually took, which
// reading the steps alone cannot tell you. A state.Middleware installed
// ambient observes every step as it runs and accumulates the step names,
// transitions, timings, and outcomes it sees into a Recorder, which renders
// the result as a Mermaid stateDiagram-v2 or an XState v5 machine config,
// and serves both over HTTP.
//
// Example records two runs of a pass, one down each side of a state.When,
// and prints the Mermaid chart both runs drew.
//
// The one honest limitation: a pipeline's structure is not statically known
// to this package — steps are closures composed at runtime — so the
// diagram is not a specification, it is a trace. It shows only the states
// and transitions actually observed, and grows as new branches are taken;
// an edge a Decision has never chosen, or a step a Parallel branch has
// never reached, simply is not in the graph yet.
//
// # Installing
//
// Register the middleware ambient, tag each run's context with the
// reconcile key so per-instance current state is tracked, and mount the
// handler wherever the controller already serves HTTP:
//
//	rec := viz.NewRecorder()
//
//	ctx = state.WithAmbientMiddleware(ctx, rec.Middleware("reconcile"))
//	ctx = viz.WithInstance(ctx, reconcileKey.String())
//	state.Run(ctx, state.AmbientDispatch(pipeline...))
//
//	mux.Handle("/viz/", http.StripPrefix("/viz", rec.Handler()))
//
// Steps built from functions (state.Do, state.NewStepFunc, state.When, ...)
// are named after those functions. A raw step with no name still appears,
// under the synthetic "step-N" name described on Recorder.Middleware.
//
// # Several pipelines
//
// One Recorder can chart any number of pipelines: install
// rec.Middleware(name) with a different name on each pass's context, and
// each gets its own chart, listed by Recorder.Pipelines.
//
// # Stately compatibility
//
// Recorder.XState's output is a plain XState v5 createMachine config, so it
// drops into https://stately.ai/viz or the XState VS Code extension for
// interactive exploration and editing, not just static viewing.
package viz
