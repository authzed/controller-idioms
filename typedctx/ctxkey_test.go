package typedctx

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCtxKeyAdapterRoundTrip(t *testing.T) {
	key := NewKey[string]()
	adapter := AsCtxKey[string](key)

	ctx := adapter.Set(context.Background(), "hello")
	require.Equal(t, "hello", adapter.MustValue(ctx))

	// the adapter delegates to the same underlying key, so values set
	// through the adapter are visible via the typedctx key directly.
	require.Equal(t, "hello", key.MustValue(ctx))
}

func TestCtxKeyAdapterWithDefaultingKey(t *testing.T) {
	key := WithDefault[string]("")
	adapter := AsCtxKey[string](key)

	ctx := adapter.Set(context.Background(), "world")
	require.Equal(t, "world", adapter.MustValue(ctx))
}
