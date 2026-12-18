package modeltest

import (
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/authzed/controller-idioms/idiomtest"
	"github.com/authzed/controller-idioms/state"
)

// defaultMaxReconcilesToConverge is used when Config.MaxReconcilesToConverge
// is not set.
const defaultMaxReconcilesToConverge = 5

// T provides test controls and randomness to an Operation. Implementations
// adapt a property-testing engine; the built-in engine is pgregory.net/rapid.
//
// T satisfies testify's require.TestingT, so operations can use require
// directly. Draws must go through T, not a separate random source, so the
// engine can shrink and replay them.
type T interface {
	Helper()
	Logf(format string, args ...any)
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
	FailNow()

	// IntRange draws an int in the inclusive range [lo, hi].
	IntRange(lo, hi int) int
	// Bool draws a bool.
	Bool() bool
}

// rapidT adapts *rapid.T to T.
type rapidT struct {
	*rapid.T
}

func (t rapidT) IntRange(lo, hi int) int { return rapid.IntRange(lo, hi).Draw(t.T, "int") }
func (t rapidT) Bool() bool              { return rapid.Bool().Draw(t.T, "bool") }

// Config configures Check: how to build a fixture and the pipeline under
// test, which cluster mutations may interleave with reconciles, and any
// invariants beyond the builtin set.
type Config struct {
	// NewFixture builds a fresh seeded fixture per rapid run.
	NewFixture func(t testing.TB) *idiomtest.Fixture
	// Steps builds the pipeline under test against the fixture (fresh per
	// run).
	Steps func(f *idiomtest.Fixture) []state.NewStep
	// Operations: named cluster mutations interleaved with reconciles. The
	// fixture is the system under test; ops mutate via f.Client().
	Operations map[string]func(t T, f *idiomtest.Fixture)
	// MaxReconcilesToConverge bounds the convergence invariant (default 5).
	MaxReconcilesToConverge int
	// Invariants appended to the builtin set; each gets the fixture after
	// the builtin invariants have driven it to quiescence (after every
	// operation, or under Interleave on "settle" and at sequence end).
	Invariants []Invariant
	// SettleTimeout bounds how long each reconcile pass waits for the
	// fixture's caches to settle first (default 2s); see
	// idiomtest.Fixture.SettleCaches.
	SettleTimeout time.Duration
	// Interleave lets operations land between single reconcile passes, not
	// only on a settled cluster. Check adds two actions: "reconcile" runs
	// one settled pass with no invariant checks, and "settle" runs the
	// builtin and custom invariants. Invariants are not checked after every
	// action, but always run once after the action sequence ends.
	// Operations may not be named "reconcile" or "settle".
	Interleave bool
	// AllowRequeueAfter lets the Convergence invariant accept a zero-write
	// pass that ends in exactly one RequeueAfter (and no other queue op),
	// for controllers whose steady state waits on a clock.
	AllowRequeueAfter bool
}

// defaultSettleTimeout is used when Config.SettleTimeout is not set.
const defaultSettleTimeout = 2 * time.Second

const (
	reconcileAction = "reconcile"
	settleAction    = "settle"
)

// Invariant is a named property Check verifies against the run's fixture:
// after every operation, or under Config.Interleave on each "settle" action
// and once at the end of the action sequence.
type Invariant struct {
	// Name identifies the invariant in failure messages.
	Name string
	// Check reports a violation of the invariant against f's current
	// state, or nil if it holds.
	Check func(f *idiomtest.Fixture) error
}

// Check runs the model test: per rapid run -- fresh fixture, then a
// rapid-driven sequence of operations each followed by reconcile-to-
// quiescence, with builtin+custom invariants checked after each batch.
//
// The builtin invariants (Convergence, Idempotency, CacheImmutability) run
// first, in that order, and each drives its own reconcile pass(es) against
// the pipeline built by cfg.Steps -- so by the time cfg.Invariants run, the
// pipeline has reached quiescence and every builtin invariant has already
// held. A builtin invariant failure stops the batch's checks there; the
// remaining custom invariants do not run for that batch.
//
// Per-iteration lifecycle: cfg.NewFixture builds a fresh Fixture (and fresh
// informers) for every rapid iteration, and Check closes it -- via
// Fixture.Close, not the outer *testing.T's Cleanup -- before that iteration
// returns, success or failure alike. Otherwise every iteration's informers
// (and their goroutines) would accumulate for the lifetime of the whole
// rapid run -- rapid drives many iterations, plus shrinks on failure --
// rather than being released as each one finishes.
//
// With cfg.Interleave set, see Config.Interleave for how the action set and
// invariant schedule change.
func Check(t *testing.T, cfg Config) {
	t.Helper()
	check(t, cfg)
}

// check is Check over testing.TB so tests can capture failures.
func check(t testing.TB, cfg Config) {
	t.Helper()

	maxPasses := cfg.MaxReconcilesToConverge
	if maxPasses <= 0 {
		maxPasses = defaultMaxReconcilesToConverge
	}
	settleTimeout := cfg.SettleTimeout
	if settleTimeout <= 0 {
		settleTimeout = defaultSettleTimeout
	}
	if cfg.Interleave {
		for _, reserved := range []string{reconcileAction, settleAction} {
			if _, ok := cfg.Operations[reserved]; ok {
				t.Fatalf("modeltest: operation name %q is reserved when Interleave is set", reserved)
				return
			}
		}
	}

	invariants := make([]Invariant, 0, len(cfg.Invariants)+3)
	var convOpts []convergenceOption
	if cfg.AllowRequeueAfter {
		convOpts = append(convOpts, allowRequeueAfter())
	}
	invariants = append(invariants, convergence(maxPasses, convOpts...), idempotency(), cacheImmutability())
	invariants = append(invariants, cfg.Invariants...)

	rapid.Check(t, func(rt *rapid.T) {
		f := cfg.NewFixture(t)
		defer f.Close()
		steps := cfg.Steps(f)
		registerPipelineWithTimeout(f, steps, settleTimeout)
		defer unregisterPipeline(f)

		checkInvariants := func(rt *rapid.T) {
			for _, inv := range invariants {
				if err := inv.Check(f); err != nil {
					rt.Fatalf("%s: %v", inv.Name, err)
				}
			}
		}

		actions := make(map[string]func(*rapid.T), len(cfg.Operations)+2)
		for name, op := range cfg.Operations {
			actions[name] = func(rt *rapid.T) { op(rapidT{rt}, f) }
		}

		if !cfg.Interleave {
			actions[""] = checkInvariants
			rt.Repeat(actions)
			return
		}

		p := pipeline{steps: steps, settleTimeout: settleTimeout}
		actions[reconcileAction] = func(*rapid.T) { runReconcile(f, p) }
		actions[settleAction] = checkInvariants
		rt.Repeat(actions)
		checkInvariants(rt)
	})
}
