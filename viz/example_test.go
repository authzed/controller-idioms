package viz_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/viz"
)

// Each step is a state named after its function, so a Recorder installed as
// ambient middleware can chart the path every run takes. Two runs, one down
// each side of the When, draw both branches.
func Example() {
	rec := viz.NewRecorder()
	ctx := state.WithAmbientMiddleware(context.Background(), rec.Middleware("widgets"))

	pass := state.Sequence(
		state.Do(fetch),
		state.When(isDeleting, state.NewTerminalStepFunc(cleanup)),
		state.Do(update),
	)

	for _, deleting := range []bool{false, true} {
		state.Run(withDeleting(ctx, deleting), pass)
	}

	chart, _ := rec.Mermaid("widgets")
	fmt.Print(chart)

	// Output:
	// stateDiagram-v2
	//     [*] --> fetch
	//     fetch --> isDeleting? : 2
	//     isDeleting? --> update : 1
	//     isDeleting? --> cleanup : 1
	//     cleanup --> [*] : terminated: deleted
}

// Machine is the same chart as data: each state with how often runs entered
// it, and whether it ever ended one.
func ExampleRecorder_Machine() {
	rec := viz.NewRecorder()
	ctx := state.WithAmbientMiddleware(context.Background(), rec.Middleware("widgets"))

	for _, deleting := range []bool{false, false, true} {
		state.Run(withDeleting(ctx, deleting), widgetPass())
	}

	fmt.Println(rec.Pipelines())
	m, _ := rec.Machine("widgets")
	for _, s := range m.States {
		fmt.Println(s.Name, s.Count, s.Terminal)
	}

	// Output:
	// [widgets]
	// fetch 3 false
	// isDeleting? 3 false
	// update 2 false
	// cleanup 1 true
}

// XState is the chart as an XState v5 machine config, ready to paste into
// Stately. Observed edges are "always" transitions; a state that ended a run
// is "final".
func ExampleRecorder_XState() {
	rec := viz.NewRecorder()
	ctx := state.WithAmbientMiddleware(context.Background(), rec.Middleware("widgets"))

	for _, deleting := range []bool{false, true} {
		state.Run(withDeleting(ctx, deleting), widgetPass())
	}

	data, _ := rec.XState("widgets")
	var machine struct {
		Initial string
		States  map[string]struct {
			Type   string
			Always []struct{ Target string }
		}
	}
	_ = json.Unmarshal(data, &machine)

	fmt.Println("initial:", machine.Initial)
	for _, name := range slices.Sorted(maps.Keys(machine.States)) {
		s := machine.States[name]
		targets := make([]string, 0, len(s.Always))
		for _, t := range s.Always {
			targets = append(targets, t.Target)
		}
		slices.Sort(targets)

		line := name
		if s.Type != "" {
			line += " (" + s.Type + ")"
		}
		if len(targets) > 0 {
			line += " -> " + strings.Join(targets, ", ")
		}
		fmt.Println(line)
	}

	// Output:
	// initial: fetch
	// cleanup (final)
	// fetch -> isDeleting?
	// isDeleting? -> cleanup, update
	// update
}

// WithInstance tags a run with the object it reconciles, so the Recorder
// keeps where each object's last pass ended.
func ExampleWithInstance() {
	rec := viz.NewRecorder(viz.WithMaxInstances(100))
	ctx := state.WithAmbientMiddleware(context.Background(), rec.Middleware("widgets"))

	state.Run(withDeleting(viz.WithInstance(ctx, "default/live"), false), widgetPass())
	state.Run(withDeleting(viz.WithInstance(ctx, "default/gone"), true), widgetPass())

	for _, inst := range rec.Instances("widgets") {
		fmt.Println(inst.ID, inst.CurrentState, inst.Outcome)
	}

	// Output:
	// default/live update continued
	// default/gone cleanup terminated
}

func widgetPass() state.NewStep {
	return state.Sequence(
		state.Do(fetch),
		state.When(isDeleting, state.NewTerminalStepFunc(cleanup)),
		state.Do(update),
	)
}

func fetch(ctx context.Context) context.Context  { return ctx }
func update(ctx context.Context) context.Context { return ctx }

// cleanup ends the pass. A controller would end it with queue.Done, which
// labels the outcome "done" the same way.
func cleanup(ctx context.Context) {
	state.RecordTermination(ctx, "deleted", nil)
}

type deletingKey struct{}

func withDeleting(ctx context.Context, deleting bool) context.Context {
	return context.WithValue(ctx, deletingKey{}, deleting)
}

func isDeleting(ctx context.Context) bool {
	deleting, _ := ctx.Value(deletingKey{}).(bool)
	return deleting
}

// Handler serves the charts a Recorder has drawn: an HTML view plus Mermaid
// and XState for each pipeline. Mount it on a debug listener.
func ExampleRecorder_Handler() {
	rec := viz.NewRecorder()

	mux := http.NewServeMux()
	mux.Handle("/viz/", http.StripPrefix("/viz", rec.Handler()))

	srv := &http.Server{Addr: "localhost:8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	_ = srv.ListenAndServe()
}
