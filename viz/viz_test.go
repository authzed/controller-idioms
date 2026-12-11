package viz

import (
	"context"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/controller-idioms/state"
)

func identity(ctx context.Context) context.Context { return ctx }

func withRecorder(ctx context.Context, rec *Recorder, pipeline string) context.Context {
	return state.WithAmbientMiddleware(ctx, rec.Middleware(pipeline))
}

func TestNamedSequence_MachineOrderEdgesAndTerminal(t *testing.T) {
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, "seq")

	pipeline := state.AmbientDispatch(
		state.Named("a", state.Do(identity)),
		state.Named("b", state.Do(identity)),
		state.Named("c", state.NewTerminalStepFunc(func(ctx context.Context) {
			state.RecordTermination(ctx, "done", nil)
		})),
	)

	state.Run(ctx, pipeline)
	state.Run(ctx, pipeline)

	m, ok := rec.Machine("seq")
	require.True(t, ok)

	require.Equal(t, "a", m.Initial)
	require.Len(t, m.States, 3)
	assert.Equal(t, "a", m.States[0].Name)
	assert.Equal(t, "b", m.States[1].Name)
	assert.Equal(t, "c", m.States[2].Name)
	assert.Equal(t, 2, m.States[0].Count)
	assert.Equal(t, 2, m.States[1].Count)
	assert.Equal(t, 2, m.States[2].Count)
	assert.True(t, m.States[2].Terminal)
	require.Len(t, m.States[2].Terminations, 1)
	assert.Equal(t, "terminated", m.States[2].Terminations[0].Outcome)
	assert.Equal(t, "done", m.States[2].Terminations[0].Detail)
	assert.Equal(t, 2, m.States[2].Terminations[0].Count)
	assert.False(t, m.States[0].Terminal)

	require.Len(t, m.Edges, 2)
	assert.Equal(t, Edge{From: "a", To: "b", Count: 2}, m.Edges[0])
	assert.Equal(t, Edge{From: "b", To: "c", Count: 2}, m.Edges[1])
}

// A state nested in another (a guard's branch, dispatched on its own) finishes
// before the state that contains it. The chart must still follow entry order:
// guard -> branch, the guard is not final, and the run's current state is the
// branch.
func TestNestedStates_RecordedInEntryOrder(t *testing.T) {
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, "nested")
	named := func(name string, step state.NewStep) state.NewStep {
		return state.Dispatch(state.Named(name, step))
	}
	stop := named("stop", state.NewTerminalStepFunc(func(ctx context.Context) {
		state.RecordTermination(ctx, "done", nil)
	}))
	pipeline := state.Sequence(
		named("start", state.Do(identity)),
		named("check?", state.When(func(context.Context) bool { return true }, stop)),
		named("unreached", state.Do(identity)),
	)

	state.Run(WithInstance(ctx, "x"), pipeline)

	m, ok := rec.Machine("nested")
	require.True(t, ok)
	require.Equal(t, "start", m.Initial)
	names := make([]string, 0, len(m.States))
	for _, s := range m.States {
		names = append(names, s.Name)
		assert.Equal(t, s.Name == "stop", s.Terminal, "only the last state entered is final; %s", s.Name)
	}
	assert.Equal(t, []string{"start", "check?", "stop"}, names, "states in the order they were entered")
	assert.Equal(t, []Edge{{From: "start", To: "check?", Count: 1}, {From: "check?", To: "stop", Count: 1}}, m.Edges)

	insts := rec.Instances("nested")
	require.Len(t, insts, 1)
	assert.Equal(t, "stop", insts[0].CurrentState)
	assert.True(t, insts[0].Terminal)
}

// A state that contains a sequence of states, the last of which continues,
// is counted once, as are the states inside it; AfterOutcome sees the
// context the last nested state passed on, not the container's own.
func TestNestedStates_EachCountedOnce(t *testing.T) {
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, "counts")
	named := func(name string, step state.NewStep) state.NewStep {
		return state.Dispatch(state.Named(name, step))
	}
	yes := func(context.Context) bool { return true }
	no := func(context.Context) bool { return false }
	pipeline := state.Sequence(
		named("a", state.Do(identity)),
		named("replace?", state.When(yes, state.Sequence(
			named("delete", state.Do(identity)),
			named("failed?", state.When(no, named("retry", state.Terminal))),
		))),
		named("create", state.Do(identity)),
		named("end", state.Terminal),
	)

	state.Run(ctx, pipeline)

	m, ok := rec.Machine("counts")
	require.True(t, ok)
	counts := map[string]int{}
	for _, s := range m.States {
		counts[s.Name] = s.Count
	}
	assert.Equal(t, map[string]int{"a": 1, "replace?": 1, "delete": 1, "failed?": 1, "create": 1, "end": 1}, counts)
	assert.Equal(t, []Edge{
		{From: "a", To: "replace?", Count: 1},
		{From: "replace?", To: "delete", Count: 1},
		{From: "delete", To: "failed?", Count: 1},
		{From: "failed?", To: "create", Count: 1},
		{From: "create", To: "end", Count: 1},
	}, m.Edges)
}

// A recorder installed partway through a run (here replacing another) charts
// only the steps it saw: another recorder's run is not its run.
func TestRecorders_KeepSeparateRuns(t *testing.T) {
	first, second := NewRecorder(), NewRecorder()
	named := func(name string, step state.NewStep) state.NewStep {
		return state.Dispatch(state.Named(name, step))
	}
	ctx := withRecorder(context.Background(), first, "first")
	state.Run(ctx, state.Sequence(
		named("a", state.Do(identity)),
		state.Do(func(ctx context.Context) context.Context {
			return withRecorder(state.WithoutAmbientMiddleware(ctx), second, "second")
		}),
		named("b", state.Do(identity)),
		named("c", state.Terminal),
	))

	m, ok := second.Machine("second")
	require.True(t, ok)
	require.Equal(t, "b", m.Initial)
	names := make([]string, 0, len(m.States))
	for _, s := range m.States {
		names = append(names, s.Name)
	}
	assert.Equal(t, []string{"b", "c"}, names)
	assert.Equal(t, []Edge{{From: "b", To: "c", Count: 1}}, m.Edges)
}

func TestDecision_BothBranchesRecorded(t *testing.T) {
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, "decision")

	choice := true
	pipeline := state.AmbientDispatch(
		state.Named("start", state.Do(identity)),
		state.Named("choose", state.Decision(
			func(context.Context) bool { return choice },
			state.Named("t", state.Do(identity)),
			state.Named("f", state.Do(identity)),
		)),
		state.Named("end", state.Do(identity)),
	)

	state.Run(ctx, pipeline)
	choice = false
	state.Run(ctx, pipeline)

	m, ok := rec.Machine("decision")
	require.True(t, ok)
	require.Equal(t, "start", m.Initial)

	// The decision is a state of its own, between start and its branches.
	assert.ElementsMatch(t, []Edge{
		{From: "start", To: "choose", Count: 2},
		{From: "choose", To: "t", Count: 1},
		{From: "choose", To: "f", Count: 1},
		{From: "t", To: "end", Count: 1},
		{From: "f", To: "end", Count: 1},
	}, m.Edges)
}

func TestInstances_TrackedPerID(t *testing.T) {
	rec := NewRecorder()
	base := withRecorder(context.Background(), rec, "instances")

	pipeline := state.AmbientDispatch(
		state.Named("a", state.Do(identity)),
		state.Named("b", state.NewTerminalStepFunc(func(ctx context.Context) {
			state.RecordTermination(ctx, "done", nil)
		})),
	)

	state.Run(WithInstance(base, "key-1"), pipeline)
	state.Run(WithInstance(base, "key-2"), pipeline)

	instances := rec.Instances("instances")
	require.Len(t, instances, 2)

	byID := make(map[string]Instance, len(instances))
	for _, inst := range instances {
		byID[inst.ID] = inst
	}
	require.Contains(t, byID, "key-1")
	require.Contains(t, byID, "key-2")
	assert.Equal(t, "b", byID["key-1"].CurrentState)
	assert.True(t, byID["key-1"].Terminal)
	assert.Equal(t, "done", byID["key-1"].Detail)
	assert.Equal(t, "b", byID["key-2"].CurrentState)
}

func TestInstances_EvictsLeastRecentlyUpdatedOnOverflow(t *testing.T) {
	rec := NewRecorder(WithMaxInstances(2))
	base := withRecorder(context.Background(), rec, "evict")

	pipeline := state.AmbientDispatch(
		state.Named("a", state.Do(identity)),
		state.Named("b", state.NewTerminalStepFunc(func(ctx context.Context) {
			state.RecordTermination(ctx, "done", nil)
		})),
	)

	state.Run(WithInstance(base, "key-1"), pipeline)
	state.Run(WithInstance(base, "key-2"), pipeline)
	// key-1 is now the least-recently-updated instance; recording a third
	// distinct instance should evict it to stay at the cap.
	state.Run(WithInstance(base, "key-3"), pipeline)

	instances := rec.Instances("evict")
	require.Len(t, instances, 2)

	byID := make(map[string]bool, len(instances))
	for _, inst := range instances {
		byID[inst.ID] = true
	}
	assert.False(t, byID["key-1"], "key-1 should have been evicted: %+v", instances)
	assert.True(t, byID["key-2"], "key-2 should still be tracked: %+v", instances)
	assert.True(t, byID["key-3"], "key-3 should still be tracked: %+v", instances)

	// The pipeline's own graph (states/edges) is unaffected by instance
	// eviction — only the per-instance view is capped.
	m, ok := rec.Machine("evict")
	require.True(t, ok)
	assert.Equal(t, 3, m.States[0].Count)
}

func TestUnnamedStep_FallsBackToOrdinal(t *testing.T) {
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, "unnamed")

	// A constructor names its step after the function it wraps; a raw
	// NewStep has no name and falls back to "step-1".
	pipeline := state.AmbientDispatch(
		func(next state.Step) state.Step { return next },
		state.Named("b", state.Do(identity)),
	)

	state.Run(ctx, pipeline)

	m, ok := rec.Machine("unnamed")
	require.True(t, ok)
	require.Len(t, m.States, 2)
	assert.Equal(t, "step-1", m.States[0].Name)
	assert.Equal(t, "b", m.States[1].Name)
	require.Len(t, m.Edges, 1)
	assert.Equal(t, Edge{From: "step-1", To: "b", Count: 1}, m.Edges[0])
}

func TestPipelines_UnknownReturnsNotOK(t *testing.T) {
	rec := NewRecorder()
	_, ok := rec.Machine("nope")
	assert.False(t, ok)
	assert.Nil(t, rec.Instances("nope"))
	assert.Empty(t, rec.Pipelines())
}

func TestConcurrentRuns_SameRecorderSamePipeline(t *testing.T) {
	rec := NewRecorder()
	base := withRecorder(context.Background(), rec, "concurrent")

	pipeline := state.AmbientDispatch(
		state.Named("a", state.Do(identity)),
		state.Named("b", state.NewTerminalStepFunc(func(ctx context.Context) {
			state.RecordTermination(ctx, "done", nil)
		})),
	)

	const goroutines = 20
	const runsEach = 10

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < runsEach; i++ {
				id := stringID(g, i)
				state.Run(WithInstance(base, id), pipeline)
			}
		}(g)
	}
	wg.Wait()

	m, ok := rec.Machine("concurrent")
	require.True(t, ok)
	require.Len(t, m.States, 2)
	assert.Equal(t, goroutines*runsEach, m.States[0].Count)
	assert.Equal(t, goroutines*runsEach, m.States[1].Count)
	require.Len(t, m.Edges, 1)
	assert.Equal(t, goroutines*runsEach, m.Edges[0].Count)

	instances := rec.Instances("concurrent")
	assert.Len(t, instances, goroutines*runsEach)
}

func stringID(g, i int) string {
	return "g" + strconv.Itoa(g) + "-" + strconv.Itoa(i)
}
