package typedctx

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/authzed/controller-idioms/state"
)

func TestBoxStep(t *testing.T) {
	key := Boxed[string]("default")
	var got string
	pipeline := state.Sequence(
		key.BoxStep(),
		// a branch writes through the box without returning ctx upstream —
		// the box (allocated by BoxStep) makes the write visible
		state.Do(func(ctx context.Context) context.Context {
			key.WithValue(ctx, "filled")
			return ctx
		}),
		state.Do(func(ctx context.Context) context.Context {
			got = key.Value(ctx)
			return ctx
		}),
	)
	state.Run(context.Background(), pipeline)
	require.Equal(t, "filled", got)
}
