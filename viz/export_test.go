package viz

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/controller-idioms/state"
)

func seqRecorder(t *testing.T, pipeline string) *Recorder {
	t.Helper()
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, pipeline)

	p := state.AmbientDispatch(
		state.Named("a", state.Do(identity)),
		state.Named("b", state.NewTerminalStepFunc(func(ctx context.Context) {
			state.RecordTermination(ctx, "done", nil)
		})),
	)
	state.Run(ctx, p)
	return rec
}

func TestXState_UnknownPipelineErrors(t *testing.T) {
	rec := NewRecorder()
	_, err := rec.XState("nope")
	require.Error(t, err)
}

func TestXState_Structure(t *testing.T) {
	rec := seqRecorder(t, "xstate")

	data, err := rec.XState("xstate")
	require.NoError(t, err)

	var cfg map[string]any
	require.NoError(t, json.Unmarshal(data, &cfg))

	assert.Equal(t, "xstate", cfg["id"])
	assert.Equal(t, "a", cfg["initial"])

	states, ok := cfg["states"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, states, "a")
	require.Contains(t, states, "b")

	a, ok := states["a"].(map[string]any)
	require.True(t, ok)
	always, ok := a["always"].([]any)
	require.True(t, ok)
	require.Len(t, always, 1)
	transition, ok := always[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "b", transition["target"])
	tMeta, ok := transition["meta"].(map[string]any)
	require.True(t, ok)
	assert.EqualValues(t, 1, tMeta["count"])
	assert.NotContains(t, a, "type")

	b, ok := states["b"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "final", b["type"])
	bMeta, ok := b["meta"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "terminated", bMeta["outcome"])
	assert.Equal(t, "done", bMeta["detail"])
}

// TestXState_SometimesTerminalStateNeverContradicts covers a Decision
// pipeline where one branch ("b") sometimes terminates the run and
// sometimes continues to another step. XState v5 forbids a "final" state
// from having transitions, so no emitted state may have both type:"final"
// and a non-empty "always" — the termination must appear instead as a
// synthetic final state reached by a named-guard "always" transition.
func TestXState_SometimesTerminalStateNeverContradicts(t *testing.T) {
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, "sometimes")

	terminate := true
	b := state.Named("b", state.NewStepFunc(func(ctx context.Context, next state.Step) state.Step {
		if terminate {
			state.RecordTermination(ctx, "done", nil)
			return nil
		}
		return state.Continue(ctx, next)
	}))
	pipeline := state.AmbientDispatch(
		state.Named("a", state.Do(identity)),
		b,
		state.Named("end", state.Do(identity)),
	)

	state.Run(ctx, pipeline) // b terminates
	terminate = false
	state.Run(ctx, pipeline) // b continues to end

	data, err := rec.XState("sometimes")
	require.NoError(t, err)

	var cfg map[string]any
	require.NoError(t, json.Unmarshal(data, &cfg))
	states, ok := cfg["states"].(map[string]any)
	require.True(t, ok)

	// No state may be simultaneously type:"final" and have a non-empty
	// "always" — that combination is not a valid XState v5 machine.
	for name, raw := range states {
		st, ok := raw.(map[string]any)
		require.True(t, ok)
		isFinal := st["type"] == "final"
		always, hasAlways := st["always"].([]any)
		assert.False(t, isFinal && hasAlways && len(always) > 0,
			"state %q is both type:final and has always transitions: %+v", name, st)
	}

	// "b" itself must not be final (it has an observed outgoing edge to
	// "end"), and must still carry an always transition to "end" plus a
	// synthetic termination state.
	bState, ok := states["b"].(map[string]any)
	require.True(t, ok, "states: %+v", states)
	assert.NotEqual(t, "final", bState["type"])
	always, ok := bState["always"].([]any)
	require.True(t, ok)
	assert.Len(t, always, 2)

	// The synthetic final state for b's termination exists and is final.
	synthetic, ok := states["b · done"].(map[string]any)
	require.True(t, ok, "states: %+v", states)
	assert.Equal(t, "final", synthetic["type"])
	meta, ok := synthetic["meta"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "terminated", meta["outcome"])
	assert.Equal(t, "done", meta["detail"])
}

// TestXState_BranchingTransitionsAreGuarded covers a Decision pipeline
// (the decision "choose" branches to both "t" and "f"). XState v5 treats every "always"
// transition after the first in a list as dead unless guarded, so every
// emitted transition must carry a distinct named guard.
func TestXState_BranchingTransitionsAreGuarded(t *testing.T) {
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, "branch")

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

	data, err := rec.XState("branch")
	require.NoError(t, err)

	var cfg map[string]any
	require.NoError(t, json.Unmarshal(data, &cfg))
	states, ok := cfg["states"].(map[string]any)
	require.True(t, ok)

	// The decision is a state of its own; the branching is out of it.
	choose, ok := states["choose"].(map[string]any)
	require.True(t, ok, "states: %+v", states)
	always, ok := choose["always"].([]any)
	require.True(t, ok)
	require.Len(t, always, 2)

	guards := make(map[string]bool, 2)
	for _, raw := range always {
		transition, ok := raw.(map[string]any)
		require.True(t, ok)
		guard, ok := transition["guard"].(string)
		require.True(t, ok, "transition missing guard: %+v", transition)
		assert.NotEmpty(t, guard)
		guards[guard] = true
	}
	assert.Len(t, guards, 2, "guards should be distinct per target: %+v", guards)
}

func TestMermaid_UnknownPipelineErrors(t *testing.T) {
	rec := NewRecorder()
	_, err := rec.Mermaid("nope")
	require.Error(t, err)
}

func TestMermaid_GoldenLines(t *testing.T) {
	rec := seqRecorder(t, "mermaid")

	out, err := rec.Mermaid("mermaid")
	require.NoError(t, err)

	assert.Contains(t, out, "stateDiagram-v2\n")
	assert.Contains(t, out, "    [*] --> a\n")
	assert.Contains(t, out, "    a --> b : 1\n")
	assert.Contains(t, out, "    b --> [*] : terminated: done\n")
}

// Mermaid's state id token stops at '-', ':', '{' and whitespace, and ';'
// ends a statement. Names with those characters get a safe id, declared
// with their raw name as its label; ids that collide get a numeric suffix.
// The lexer also reads a keyword before an id, so a name starting with
// click, href or default, or equal to another keyword, gets a prefixed id.
func TestMermaid_SanitizesIDsAndLabels(t *testing.T) {
	rec := NewRecorder()
	ctx := withRecorder(context.Background(), rec, "names")

	p := state.AmbientDispatch(
		func(next state.Step) state.Step { return next }, // unnamed: step-1
		state.Named("check-status", state.Do(identity)),
		state.Named("check status", state.Do(identity)),
		state.Named("defaultSpec", state.Do(identity)),
		state.Named("note", state.Do(identity)),
		state.Named("stateDiagram", state.Do(identity)),
		state.Named("ok", state.NewTerminalStepFunc(func(ctx context.Context) {
			state.RecordTermination(ctx, "done; really", nil)
		})),
	)
	state.Run(ctx, p)

	out, err := rec.Mermaid("names")
	require.NoError(t, err)

	assert.Equal(t, `stateDiagram-v2
    state "step-1" as step_1
    state "check-status" as check_status
    state "check status" as check_status_2
    state "defaultSpec" as s_defaultSpec
    state "note" as s_note
    state "stateDiagram" as s_stateDiagram
    [*] --> step_1
    step_1 --> check_status : 1
    check_status --> check_status_2 : 1
    check_status_2 --> s_defaultSpec : 1
    s_defaultSpec --> s_note : 1
    s_note --> s_stateDiagram : 1
    s_stateDiagram --> ok : 1
    ok --> [*] : terminated: done, really
`, out)
}
