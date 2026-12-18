package viz

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/state"
)

// instanceIDKey holds the machine-instance id set by WithInstance.
var instanceIDKey = ctxkey.New[string]()

// runKeys are the context keys one Recorder threads through a run. Each
// Recorder has its own, so a recorder installed partway through a run (or
// alongside another) charts only the steps it observed.
type runKeys struct {
	// start holds the time a step's Before hook fired, read back in
	// AfterOutcome to measure the step's duration.
	start *ctxkey.Key[time.Time]
	// box holds the per-run accumulator: the step entered most recently (for
	// edge recording) and a step counter (for the unnamed-step fallback). It
	// is installed once, by the first step's Before hook in a run, and
	// forwarded through the rest of the run via the threaded context — see
	// Recorder.Middleware.
	box *ctxkey.Key[*runBox]
	// entry holds this step's entry: its position in the run and the step
	// entered before it.
	entry *ctxkey.Key[*entry]
}

// runBox is the per-run accumulator described above. Parallel branches share
// one run and may fire Before/AfterOutcome concurrently on the same box, so
// every access is mutex-guarded (mirroring status/status.go's box).
type runBox struct {
	mu    sync.Mutex
	last  *entry
	index int
}

// entry is one step as it was entered. Edges follow entry order, not
// completion order: a step that contains other dispatched steps (a guard and
// the branch it chose) finishes after them.
type entry struct {
	ordinal int
	prev    *entry
	// enclosing is the step this one is nested in, if any; closed is set
	// when the step finishes. Both are guarded by the run's box.
	enclosing *entry
	closed    bool
	// ctx carries the step's name-capture slot, which state.Named fills as
	// soon as the step is entered, before anything nested in it runs.
	ctx context.Context
}

// openEntry walks from e out through the steps it is nested in to the first
// that has not finished. The caller holds the run's box lock.
func openEntry(e *entry) *entry {
	for e != nil && e.closed {
		e = e.enclosing
	}
	return e
}

func (e *entry) name() string {
	if name := state.CapturedStepName(e.ctx); name != "" {
		return name
	}
	return fmt.Sprintf("step-%d", e.ordinal)
}

// WithInstance tags ctx with a machine-instance id — typically the
// reconcile key — so Recorder tracks this run's current state per instance.
// Without it, runs still accumulate the shared graph anonymously: the
// observed states and edges are recorded either way, only the per-instance
// view in Instances is skipped.
//
// Reconcile keys are high-cardinality — one per object the controller has
// ever touched — so each pipeline's tracked-instance set is capped
// (DefaultMaxInstances, override with WithMaxInstances); once a pipeline
// reaches the cap, recording a new instance ID evicts the
// least-recently-updated one to keep memory bounded.
func WithInstance(ctx context.Context, id string) context.Context {
	return instanceIDKey.Set(ctx, id)
}

// DefaultMaxInstances is the per-pipeline instance-tracking cap a Recorder
// uses unless overridden with WithMaxInstances. See WithInstance.
const DefaultMaxInstances = 1024

// Option configures a Recorder at construction time.
type Option func(*Recorder)

// WithMaxInstances overrides DefaultMaxInstances: the number of
// WithInstance-tagged instances each pipeline tracks before Recorder starts
// evicting the least-recently-updated one to admit new instances. n <= 0
// disables the cap, tracking every instance ever observed.
func WithMaxInstances(n int) Option {
	return func(r *Recorder) { r.maxInstances = n }
}

// Recorder accumulates the observed statechart for one or more named
// pipelines as state.Middleware records steps executing. It is safe for
// concurrent use: multiple pipelines, and multiple concurrent runs of the
// same pipeline, may share one Recorder.
type Recorder struct {
	mu           sync.Mutex
	pipelines    map[string]*pipelineState
	maxInstances int
	keys         runKeys
}

// NewRecorder returns an empty Recorder. Pipelines appear in Pipelines and
// Machine once their middleware has observed at least one step.
func NewRecorder(opts ...Option) *Recorder {
	r := &Recorder{
		pipelines:    make(map[string]*pipelineState),
		maxInstances: DefaultMaxInstances,
		keys: runKeys{
			start: ctxkey.New[time.Time](),
			box:   ctxkey.New[*runBox](),
			entry: ctxkey.New[*entry](),
		},
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// pipelineOrCreate returns the named pipeline's accumulator, creating it if
// this is the first time it has been observed.
func (r *Recorder) pipelineOrCreate(name string) *pipelineState {
	r.mu.Lock()
	defer r.mu.Unlock()
	ps, ok := r.pipelines[name]
	if !ok {
		ps = newPipelineState(r.maxInstances)
		r.pipelines[name] = ps
	}
	return ps
}

// pipelineIfExists returns the named pipeline's accumulator without
// creating one, for read paths where an unknown pipeline is a 404, not an
// empty result.
func (r *Recorder) pipelineIfExists(name string) (*pipelineState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ps, ok := r.pipelines[name]
	return ps, ok
}

// Pipelines returns the names of every pipeline this Recorder has observed
// at least one step from, sorted for a stable listing.
func (r *Recorder) Pipelines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.pipelines))
}

// Middleware returns the recording middleware for one named pipeline.
// Install it ambient with state.WithAmbientMiddleware (so it observes every
// step dispatched under state.AmbientDispatch), or apply it directly via
// its Wrap method.
//
// Recording mechanics: the Before hook allocates a step-name capture slot
// (state.WithStepNameCapture — the same mechanism middleware.Log uses,
// necessary because Middleware.Wrap's own before hook fires ahead of
// state.Named, so the step's name is not yet in context when Before runs)
// and a start time, and — on the first step of a run — installs a runBox
// that threads forward through the rest of the run via the context
// Before/AfterOutcome hooks return. Before also notes the step entered just
// before this one: edges follow entry order, so a step that contains others
// (a guard and the branch it took, each dispatched) draws as guard -> branch,
// although the guard finishes last. The AfterOutcome hook reads the captured
// name (falling back to a synthetic "step-N", N being the step's position in
// the run, for raw steps with no name), records this step's visit and duration
// and the edge from the step entered before it, and — only if no step was
// entered after it, so it is where the run ended — marks the state final on
// state.OutcomeTerminated and updates the instance's current state (when
// the context is tagged with WithInstance).
func (r *Recorder) Middleware(pipeline string) state.Middleware {
	return state.Compose(
		state.Before(func(ctx context.Context) context.Context {
			ctx = state.WithStepNameCapture(ctx)
			ctx = r.keys.start.Set(ctx, time.Now())
			box, ok := r.keys.box.Value(ctx)
			if !ok || box == nil {
				box = &runBox{}
				ctx = r.keys.box.Set(ctx, box)
			}
			// The last step entered along this context is the step this one
			// is nested in, or a finished one inside it.
			lineage, _ := r.keys.entry.Value(ctx)
			e := &entry{}
			ctx = r.keys.entry.Set(ctx, e)
			e.ctx = ctx
			box.mu.Lock()
			box.index++
			e.ordinal, e.prev = box.index, box.last
			e.enclosing = openEntry(lineage)
			box.last = e
			box.mu.Unlock()
			// The step entered before this one has a name by now: list it,
			// and the edge into it, so the chart reads in entry order.
			if p := e.prev; p != nil {
				ps := r.pipelineOrCreate(pipeline)
				ps.ensureState(p.name())
				if p.prev != nil {
					ps.ensureEdge(p.prev.name(), p.name())
				}
			}
			return ctx
		}),
		state.AfterOutcome(func(ctx context.Context, outcome state.Outcome) context.Context {
			// ctx is what the step passed on: for a step that contains others,
			// the context of the last one nested in it. Steps nested in this
			// one have all finished, so the first open entry up that chain is
			// this step.
			box, ok := r.keys.box.Value(ctx)
			if !ok || box == nil {
				return ctx
			}
			lineage, _ := r.keys.entry.Value(ctx)
			box.mu.Lock()
			e := openEntry(lineage)
			if e != nil {
				e.closed = true
			}
			// A step that contains others reports the outcome of the steps
			// nested in it; only the last step entered is where the run is.
			last := box.last == e
			box.mu.Unlock()
			if e == nil {
				return ctx
			}

			var dur time.Duration
			if start, ok := r.keys.start.Value(e.ctx); ok && !start.IsZero() {
				dur = time.Since(start)
			}

			var prev string
			if e.prev != nil {
				prev = e.prev.name()
			}
			instanceID, _ := instanceIDKey.Value(e.ctx)

			ps := r.pipelineOrCreate(pipeline)
			ps.record(e.name(), dur, e.prev != nil, prev, outcome, last, instanceID)

			return ctx
		}),
	)
}

// pipelineState is the accumulator for one pipeline's observed graph:
// states, edges, and per-instance current state. All fields are guarded by
// mu; the *Order slices preserve first-observed order for deterministic
// exports.
type pipelineState struct {
	mu sync.Mutex

	initial string

	stateOrder []string
	states     map[string]*stateEntry

	edgeOrder []edgeKey
	edges     map[edgeKey]*edgeEntry

	instanceOrder []string
	instances     map[string]*instanceEntry
	maxInstances  int
}

func newPipelineState(maxInstances int) *pipelineState {
	return &pipelineState{
		states:       make(map[string]*stateEntry),
		edges:        make(map[edgeKey]*edgeEntry),
		instances:    make(map[string]*instanceEntry),
		maxInstances: maxInstances,
	}
}

type edgeKey struct {
	from, to string
}

// terminationKey identifies one distinct outcome+detail combination a state
// has been observed ending a run with.
type terminationKey struct {
	outcome, detail string
}

type stateEntry struct {
	count    int
	duration time.Duration

	// terminationOrder and terminations record every distinct (outcome,
	// detail) combination this state has been observed ending a run with,
	// in first-observed order, each with an occurrence count. A state is
	// terminal (has ever ended a run with state.OutcomeTerminated) iff this
	// is non-empty — see State.Terminal.
	terminationOrder []terminationKey
	terminations     map[terminationKey]int
}

type edgeEntry struct {
	count int
}

type instanceEntry struct {
	current  string
	outcome  string
	detail   string
	terminal bool
	updated  time.Time
}

// ensureState lists name if it is new, without counting a visit.
func (ps *pipelineState) ensureState(name string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.stateLocked(name)
}

func (ps *pipelineState) stateLocked(name string) *stateEntry {
	st, ok := ps.states[name]
	if !ok {
		st = &stateEntry{}
		ps.states[name] = st
		ps.stateOrder = append(ps.stateOrder, name)
	}
	return st
}

// ensureEdge lists the edge from -> to if it is new, without counting it.
func (ps *pipelineState) ensureEdge(from, to string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.edgeLocked(from, to)
}

func (ps *pipelineState) edgeLocked(from, to string) *edgeEntry {
	ek := edgeKey{from: from, to: to}
	e, ok := ps.edges[ek]
	if !ok {
		e = &edgeEntry{}
		ps.edges[ek] = e
		ps.edgeOrder = append(ps.edgeOrder, ek)
	}
	return e
}

// record counts one visit to name. hasPrev is false for a run's first step —
// that name becomes the machine's initial state the first time it is
// observed — and true otherwise, in which case prev->name is counted as an
// edge. last says whether name was the last step entered when it finished:
// only then does its outcome describe where the run ended.
func (ps *pipelineState) record(name string, dur time.Duration, hasPrev bool, prev string, outcome state.Outcome, last bool, instanceID string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	st := ps.stateLocked(name)
	st.count++
	st.duration += dur
	if !last {
		outcome = state.Outcome{Kind: state.OutcomeContinued}
	}
	if outcome.Kind == state.OutcomeTerminated {
		tk := terminationKey{outcome: outcome.Kind.String(), detail: outcome.Detail}
		if st.terminations == nil {
			st.terminations = make(map[terminationKey]int)
		}
		if _, ok := st.terminations[tk]; !ok {
			st.terminationOrder = append(st.terminationOrder, tk)
		}
		st.terminations[tk]++
	}

	if !hasPrev {
		if ps.initial == "" {
			ps.initial = name
		}
	} else {
		ps.edgeLocked(prev, name).count++
	}

	if instanceID != "" && last {
		inst, ok := ps.instances[instanceID]
		if !ok {
			if ps.maxInstances > 0 && len(ps.instances) >= ps.maxInstances {
				ps.evictLRUInstanceLocked()
			}
			inst = &instanceEntry{}
			ps.instances[instanceID] = inst
			ps.instanceOrder = append(ps.instanceOrder, instanceID)
		}
		inst.current = name
		inst.outcome = outcome.Kind.String()
		inst.detail = outcome.Detail
		inst.terminal = outcome.Kind == state.OutcomeTerminated
		inst.updated = time.Now()
	}
}

// evictLRUInstanceLocked removes the least-recently-updated tracked
// instance to make room for a new one. Called with ps.mu held, only when
// ps.instances is at capacity. No-op if there is nothing to evict.
func (ps *pipelineState) evictLRUInstanceLocked() {
	if len(ps.instanceOrder) == 0 {
		return
	}
	oldestIdx := 0
	oldestID := ps.instanceOrder[0]
	oldestTime := ps.instances[oldestID].updated
	for i, id := range ps.instanceOrder[1:] {
		if t := ps.instances[id].updated; t.Before(oldestTime) {
			oldestIdx = i + 1
			oldestID = id
			oldestTime = t
		}
	}
	delete(ps.instances, oldestID)
	ps.instanceOrder = append(ps.instanceOrder[:oldestIdx], ps.instanceOrder[oldestIdx+1:]...)
}

// Machine is a point-in-time copy of one pipeline's observed statechart.
type Machine struct {
	// Initial is the first-observed entry state: the name of whichever step
	// started the first run this Recorder saw for the pipeline.
	Initial string
	States  []State
	Edges   []Edge
}

// State is one observed step: how many times it has been entered, the
// cumulative time spent in it, and — if it was ever seen ending a run via
// state.RecordTermination — every distinct terminal outcome observed.
type State struct {
	Name     string
	Count    int
	Duration time.Duration
	// Terminal reports whether this step has ever ended a run with
	// state.OutcomeTerminated. Equivalent to len(Terminations) > 0. A state
	// can be Terminal and still have outgoing edges: the same step ended
	// some runs and continued others.
	Terminal bool
	// Terminations lists each distinct outcome+detail combination this
	// state has been observed ending a run with, in first-observed order.
	// Empty unless Terminal.
	Terminations []Termination
}

// Termination is one distinct outcome+detail combination a state has been
// observed ending a run with, and how many times it was observed.
type Termination struct {
	// Outcome is the outcome kind label (see state.OutcomeKind.String).
	Outcome string
	// Detail is the state.RecordTermination detail attested for this
	// outcome. May be empty if no detail was attested.
	Detail string
	Count  int
}

// Edge is one observed prev-to-current step transition and how many runs
// have taken it.
type Edge struct {
	From, To string
	Count    int
}

// Instance is one machine instance's last-observed state, tagged via
// WithInstance.
type Instance struct {
	ID           string
	CurrentState string
	Outcome      string
	Detail       string
	Terminal     bool
	UpdatedAt    time.Time
}

// Machine returns a snapshot of the named pipeline's observed statechart.
// ok is false if the pipeline has not been observed.
func (r *Recorder) Machine(pipeline string) (Machine, bool) {
	ps, ok := r.pipelineIfExists(pipeline)
	if !ok {
		return Machine{}, false
	}

	ps.mu.Lock()
	defer ps.mu.Unlock()

	m := Machine{Initial: ps.initial}
	for _, name := range ps.stateOrder {
		st := ps.states[name]
		s := State{
			Name:     name,
			Count:    st.count,
			Duration: st.duration,
			Terminal: len(st.terminations) > 0,
		}
		for _, tk := range st.terminationOrder {
			s.Terminations = append(s.Terminations, Termination{
				Outcome: tk.outcome,
				Detail:  tk.detail,
				Count:   st.terminations[tk],
			})
		}
		m.States = append(m.States, s)
	}
	for _, ek := range ps.edgeOrder {
		e := ps.edges[ek]
		m.Edges = append(m.Edges, Edge{From: ek.from, To: ek.to, Count: e.count})
	}
	return m, true
}

// Instances returns a snapshot of every tagged machine instance observed
// for the named pipeline, in first-observed order. Returns nil for an
// unknown pipeline.
func (r *Recorder) Instances(pipeline string) []Instance {
	ps, ok := r.pipelineIfExists(pipeline)
	if !ok {
		return nil
	}

	ps.mu.Lock()
	defer ps.mu.Unlock()

	out := make([]Instance, 0, len(ps.instanceOrder))
	for _, id := range ps.instanceOrder {
		inst := ps.instances[id]
		out = append(out, Instance{
			ID:           id,
			CurrentState: inst.current,
			Outcome:      inst.outcome,
			Detail:       inst.detail,
			Terminal:     inst.terminal,
			UpdatedAt:    inst.updated,
		})
	}
	return out
}
