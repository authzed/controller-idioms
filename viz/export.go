package viz

import (
	"encoding/json"
	"fmt"
	"strings"
)

// xstateConfig mirrors the shape XState v5's createMachine expects, and the
// shape Stately's visualizer imports. See:
// https://stately.ai/docs/machines
type xstateConfig struct {
	ID      string                 `json:"id"`
	Initial string                 `json:"initial,omitempty"`
	States  map[string]xstateState `json:"states"`
}

type xstateState struct {
	// Type is "final" for a state that has ever ended a run with
	// state.OutcomeTerminated.
	Type   string             `json:"type,omitempty"`
	Always []xstateTransition `json:"always,omitempty"`
	Meta   map[string]any     `json:"meta,omitempty"`
}

type xstateTransition struct {
	Target string `json:"target"`
	// Guard is a name, not a wired predicate: see the note on XState below.
	Guard string         `json:"guard,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

// XState renders the named pipeline's observed statechart as an XState v5
// createMachine config: states keyed by step name, observed edges as
// eventless "always" transitions carrying an observed-count in meta, and
// steps observed ending a run as type:"final" states carrying their outcome
// and detail in meta.
//
// XState v5 forbids a "final" state from having any transitions, but a
// pipeline step can both end some runs and continue in others (Detail is
// attested per-run — see state.RecordTermination). When a state has any
// observed outgoing edge, it is never emitted as type:"final"; instead each
// distinct outcome+detail it was observed terminating with becomes its own
// synthetic final state — named "<state> · <detail>" ("<state> ·
// terminated" if detail is empty) — reached from the source state by an
// "always" transition, so the config stays a valid machine instead of
// silently dropping either the outgoing edges or the terminal marker. A
// state observed only as terminal, with a single outcome+detail, keeps the
// simpler plain type:"final" form.
//
// The config is descriptive, not executable: XState v5 requires every
// "always" transition beyond the first in a list to carry a guard (an
// unguarded one is taken unconditionally, making later entries dead code),
// so every emitted transition carries a synthetic named guard
// ("observed:<from>-><to>") purely as a placeholder for visual fidelity in
// Stately — wire real guard functions before treating this as a runnable
// machine.
//
// Returns an error if the pipeline has not been observed.
func (r *Recorder) XState(pipeline string) ([]byte, error) {
	m, ok := r.Machine(pipeline)
	if !ok {
		return nil, fmt.Errorf("viz: unknown pipeline %q", pipeline)
	}

	transitions := make(map[string][]xstateTransition, len(m.Edges))
	for _, e := range m.Edges {
		transitions[e.From] = append(transitions[e.From], xstateTransition{
			Target: e.To,
			Guard:  guardName(e.From, e.To),
			Meta:   map[string]any{"count": e.Count},
		})
	}

	states := make(map[string]xstateState, len(m.States))
	for _, s := range m.States {
		outgoing := transitions[s.Name]
		meta := map[string]any{
			"count":      s.Count,
			"durationMs": float64(s.Duration.Microseconds()) / 1000.0,
		}

		if len(outgoing) == 0 && len(s.Terminations) == 1 {
			// Plain final: never observed continuing, and only ever
			// observed ending with one outcome+detail. No synthetic state
			// needed.
			t := s.Terminations[0]
			meta["outcome"] = t.Outcome
			meta["detail"] = t.Detail
			states[s.Name] = xstateState{Type: "final", Meta: meta}
			continue
		}

		for _, t := range s.Terminations {
			finalName := terminationStateName(s.Name, t.Detail)
			states[finalName] = xstateState{
				Type: "final",
				Meta: map[string]any{
					"outcome": t.Outcome,
					"detail":  t.Detail,
					"count":   t.Count,
				},
			}
			outgoing = append(outgoing, xstateTransition{
				Target: finalName,
				Guard:  guardName(s.Name, finalName),
				Meta:   map[string]any{"count": t.Count},
			})
		}

		states[s.Name] = xstateState{Always: outgoing, Meta: meta}
	}

	cfg := xstateConfig{ID: pipeline, Initial: m.Initial, States: states}
	return json.MarshalIndent(cfg, "", "  ")
}

// guardName synthesizes a descriptive, unique guard name for an observed
// always transition — see the note on XState.
func guardName(from, to string) string {
	return "observed:" + from + "->" + to
}

// terminationStateName names the synthetic final state for one outcome a
// sometimes-terminal state was observed ending a run with — see the note on
// XState.
func terminationStateName(state, detail string) string {
	if detail == "" {
		return state + " · terminated"
	}
	return state + " · " + detail
}

// Mermaid renders the named pipeline's observed statechart as a Mermaid
// stateDiagram-v2: an entry arrow to the initial state, each observed edge
// labeled with its observed count, and an exit arrow from every terminal
// state labeled with its outcome and detail. Returns an error if the
// pipeline has not been observed.
//
// A state name that is not a valid Mermaid id (it holds a '-', whitespace or
// another character outside [A-Za-z0-9_?], or Mermaid would read it as a
// keyword such as "note" or "defaultSpec") is drawn under a safe id, declared
// first as `state "<name>" as <id>` so the chart still shows the name.
func (r *Recorder) Mermaid(pipeline string) (string, error) {
	m, ok := r.Machine(pipeline)
	if !ok {
		return "", fmt.Errorf("viz: unknown pipeline %q", pipeline)
	}

	ids := newMermaidIDs()
	var decls strings.Builder
	for _, s := range m.States {
		if id := ids.of(s.Name); id != s.Name {
			fmt.Fprintf(&decls, "    state \"%s\" as %s\n", mermaidLabel(strings.ReplaceAll(s.Name, `"`, "'")), id)
		}
	}

	var b strings.Builder
	b.WriteString("stateDiagram-v2\n")
	b.WriteString(decls.String())
	if m.Initial != "" {
		fmt.Fprintf(&b, "    [*] --> %s\n", ids.of(m.Initial))
	}
	for _, e := range m.Edges {
		fmt.Fprintf(&b, "    %s --> %s : %d\n", ids.of(e.From), ids.of(e.To), e.Count)
	}
	for _, s := range m.States {
		for _, t := range s.Terminations {
			note := t.Outcome
			if t.Detail != "" {
				note = fmt.Sprintf("%s: %s", note, t.Detail)
			}
			fmt.Fprintf(&b, "    %s --> [*] : %s\n", ids.of(s.Name), mermaidLabel(note))
		}
	}
	return b.String(), nil
}

// mermaidIDs assigns each state name a Mermaid id, in first-seen order. A
// name that is already a valid id keeps it; any other character becomes '_',
// and an id Mermaid would read as a keyword gets the prefix "s_". An id
// already taken gets the first free suffix _2, _3, ...
type mermaidIDs struct {
	byName map[string]string
	used   map[string]bool
}

func newMermaidIDs() *mermaidIDs {
	return &mermaidIDs{byName: map[string]string{}, used: map[string]bool{}}
}

func (m *mermaidIDs) of(name string) string {
	if id, ok := m.byName[name]; ok {
		return id
	}
	base := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '?':
			return r
		}
		return '_'
	}, name)
	if base == "" {
		base = "_"
	}
	if mermaidKeyword(base) {
		base = "s_" + base
	}
	id := base
	for n := 2; m.used[id]; n++ {
		id = fmt.Sprintf("%s_%d", base, n)
	}
	m.used[id] = true
	m.byName[name] = id
	return id
}

// mermaidKeyword reports whether Mermaid's state lexer, which is
// case-insensitive and tries keywords before ids, would read id as a keyword:
// one starting with click, href or default, or one that is exactly another
// statement keyword.
func mermaidKeyword(id string) bool {
	lower := strings.ToLower(id)
	for _, prefix := range []string{"click", "href", "default"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	switch lower {
	case "state", "note", "class", "style", "scale", "classdef", "statediagram":
		return true
	}
	return false
}

// mermaidLabel makes s safe as a Mermaid label: ';' and line breaks end a
// statement, so they become ',' and ' '.
func mermaidLabel(s string) string {
	return strings.NewReplacer(";", ",", "\r", " ", "\n", " ").Replace(s)
}
