package state

import (
	"context"
	"iter"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/authzed/ctxkey"
)

// ============================================================================
// When
// ============================================================================

func TestWhen_TruePath(t *testing.T) {
	var ranTrue, ranNext bool

	pipeline := Sequence(
		When(
			func(context.Context) bool { return true },
			NewTerminalStepFunc(func(context.Context) { ranTrue = true }),
		),
		NewTerminalStepFunc(func(context.Context) { ranNext = true }),
	)

	Run(context.Background(), pipeline)

	require.True(t, ranTrue, "true branch should have run")
	require.False(t, ranNext, "pipeline should have terminated in the true branch, never reaching next")
}

func TestWhen_FalsePath(t *testing.T) {
	var ranTrue, ranNext bool

	pipeline := Sequence(
		When(
			func(context.Context) bool { return false },
			NewTerminalStepFunc(func(context.Context) { ranTrue = true }),
		),
		NewTerminalStepFunc(func(context.Context) { ranNext = true }),
	)

	Run(context.Background(), pipeline)

	require.False(t, ranTrue, "true branch should not have run")
	require.True(t, ranNext, "false path should fall through to next (Noop semantics)")
}

func TestWhen_MoreStepsRunInOrder(t *testing.T) {
	var got []string
	record := func(s string) NewStep {
		return Do(func(ctx context.Context) context.Context { got = append(got, s); return ctx })
	}

	Run(context.Background(), Sequence(
		When(func(context.Context) bool { return true }, record("a"), record("b"), Terminal),
		record("next"),
	))

	require.Equal(t, []string{"a", "b"}, got, "the branch runs its steps in order and ends where they end")
}

func TestExit_RunsStepsThenStops(t *testing.T) {
	var got []string
	record := func(s string) NewStep {
		return Do(func(ctx context.Context) context.Context { got = append(got, s); return ctx })
	}

	Run(context.Background(), Sequence(
		NewStepFunc(func(ctx context.Context, _ Step) Step {
			return Exit(ctx, record("a"), record("b"))
		}),
		record("next"),
	))

	require.Equal(t, []string{"a", "b"}, got, "Exit runs its steps and never reaches the step's next")
}

// ============================================================================
// ForEach
// ============================================================================

var forEachOrderKey = ctxkey.New[[]int]()

func appendOrder(ctx context.Context, i int) context.Context {
	order, _ := forEachOrderKey.Value(ctx)
	return forEachOrderKey.Set(ctx, append(order, i))
}

func TestForEach_CtxThreadingAcrossItems(t *testing.T) {
	items := []int{1, 2, 3}

	var observedAtEachStep [][]int

	pipeline := ForEach(
		func(context.Context) []int { return items },
		func(i int) NewStep {
			return Do(func(ctx context.Context) context.Context {
				ctx = appendOrder(ctx, i)
				order, _ := forEachOrderKey.Value(ctx)
				observedAtEachStep = append(observedAtEachStep, append([]int(nil), order...))
				return ctx
			})
		},
	)

	var finalOrder []int
	full := Sequence(pipeline, Do(func(ctx context.Context) context.Context {
		finalOrder, _ = forEachOrderKey.Value(ctx)
		return ctx
	}))

	Run(context.Background(), full)

	// Each item observes everything written by items before it.
	require.Equal(t, [][]int{{1}, {1, 2}, {1, 2, 3}}, observedAtEachStep)
	// The next step after ForEach observes the fully threaded context.
	require.Equal(t, []int{1, 2, 3}, finalOrder)
}

func TestForEach_TerminalInItemStopsRemainingItemsAndDownstream(t *testing.T) {
	items := []int{1, 2, 3}

	var ran []int
	var nextRan bool

	pipeline := Sequence(
		ForEach(
			func(context.Context) []int { return items },
			func(i int) NewStep {
				if i == 2 {
					return NewTerminalStepFunc(func(context.Context) { ran = append(ran, i) })
				}
				return Do(func(ctx context.Context) context.Context {
					ran = append(ran, i)
					return ctx
				})
			},
		),
		NewTerminalStepFunc(func(context.Context) { nextRan = true }),
	)

	Run(context.Background(), pipeline)

	require.Equal(t, []int{1, 2}, ran, "item 3 should never run once item 2 terminates")
	require.False(t, nextRan, "the step after ForEach should never run once an item terminates")
}

func TestForEach_EmptyItemsContinues(t *testing.T) {
	var itemStepRan, nextRan bool

	pipeline := Sequence(
		ForEach(
			func(context.Context) []int { return nil },
			func(int) NewStep {
				return Do(func(ctx context.Context) context.Context {
					itemStepRan = true
					return ctx
				})
			},
		),
		NewTerminalStepFunc(func(context.Context) { nextRan = true }),
	)

	Run(context.Background(), pipeline)

	require.False(t, itemStepRan, "no items means the item step function is never invoked")
	require.True(t, nextRan, "an empty items slice should continue on to next")
}

func TestForEach_ItemsEvaluatedAtExecutionTime(t *testing.T) {
	// itemsToUse is empty at the time ForEach(...) is called (construction
	// time). If ForEach evaluated items(ctx) eagerly at construction, seen
	// would remain empty. It must only be evaluated once Run executes the
	// pipeline, by which point itemsToUse has been mutated.
	var itemsToUse []int
	itemsFn := func(context.Context) []int { return itemsToUse }

	var seen []int
	pipeline := ForEach(
		itemsFn,
		func(i int) NewStep {
			return Do(func(ctx context.Context) context.Context {
				seen = append(seen, i)
				return ctx
			})
		},
	)

	// Mutate after construction, before execution.
	itemsToUse = []int{7, 8, 9}

	Run(context.Background(), pipeline)

	require.Equal(t, []int{7, 8, 9}, seen)
}

func TestForEach_SeqRunsItemsInOrderAndThreadsCtx(t *testing.T) {
	var finalOrder []int
	Run(context.Background(), Sequence(
		ForEach(
			func(context.Context) iter.Seq[int] { return slices.Values([]int{3, 1, 2}) },
			func(i int) NewStep {
				return Do(func(ctx context.Context) context.Context { return appendOrder(ctx, i) })
			},
		),
		Do(func(ctx context.Context) context.Context {
			finalOrder, _ = forEachOrderKey.Value(ctx)
			return ctx
		}),
	))

	require.Equal(t, []int{3, 1, 2}, finalOrder, "items run in the Seq's order, threading ctx to the step after ForEach")
}

func TestForEach_SeqTerminalInItemStopsRemainingItemsAndDownstream(t *testing.T) {
	var ran []int
	var nextRan bool

	Run(context.Background(), Sequence(
		ForEach(
			func(context.Context) iter.Seq[int] {
				return func(yield func(int) bool) {
					for i := 1; i <= 3; i++ {
						if !yield(i) {
							return
						}
					}
				}
			},
			func(i int) NewStep {
				if i == 2 {
					return NewTerminalStepFunc(func(context.Context) { ran = append(ran, i) })
				}
				return Do(func(ctx context.Context) context.Context { ran = append(ran, i); return ctx })
			},
		),
		NewTerminalStepFunc(func(context.Context) { nextRan = true }),
	))

	require.Equal(t, []int{1, 2}, ran, "item 3 should never run once item 2 terminates")
	require.False(t, nextRan, "the step after ForEach should never run once an item terminates")
}

func TestForEach_NilSeqContinues(t *testing.T) {
	var itemStepRan, nextRan bool

	Run(context.Background(), Sequence(
		ForEach(
			func(context.Context) iter.Seq[int] { return nil },
			func(int) NewStep { itemStepRan = true; return Noop },
		),
		NewTerminalStepFunc(func(context.Context) { nextRan = true }),
	))

	require.False(t, itemStepRan)
	require.True(t, nextRan, "a nil Seq is empty and continues on to next")
}

func TestForEach_InfersTFromSeq(t *testing.T) {
	// No type arguments: C = iter.Seq[string], and T = string follows from
	// the Items constraint. The explicit-instantiation forms must agree.
	names := func(context.Context) iter.Seq[string] { return slices.Values([]string{"a", "b"}) }
	var got []string
	step := func(s string) NewStep {
		return Do(func(ctx context.Context) context.Context { got = append(got, s); return ctx })
	}

	inferred := ForEach(names, step)
	explicit := ForEach[string, iter.Seq[string]](names, step)
	partial := ForEach[string](names, step)

	for _, p := range []NewStep{inferred, explicit, partial} {
		Run(context.Background(), p)
	}
	require.Equal(t, []string{"a", "b", "a", "b", "a", "b"}, got)
}
