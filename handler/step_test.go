package handler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/authzed/controller-idioms/state"
)

type testKey string

// terminatingHandler never calls next: the bridge must terminate.
type terminatingHandler struct{ ran *bool }

func (h *terminatingHandler) Handle(_ context.Context) { *h.ran = true }

// passthroughHandler calls next with a modified context.
type passthroughHandler struct {
	next ContextHandler
}

func (h *passthroughHandler) Handle(ctx context.Context) {
	h.next.Handle(context.WithValue(ctx, testKey("bridged"), "yes"))
}

func TestAsStepTerminatesWhenNextNotCalled(t *testing.T) {
	handlerRan := false
	downstreamRan := false
	pipeline := state.Sequence(
		AsStep(func(_ ContextHandler) ContextHandler {
			return &terminatingHandler{ran: &handlerRan}
		}),
		state.Do(func(ctx context.Context) context.Context {
			downstreamRan = true
			return ctx
		}),
	)
	state.Run(context.Background(), pipeline)
	require.True(t, handlerRan)
	require.False(t, downstreamRan, "next was never called, so the pipeline must stop")
}

func TestAsStepContinuesWithModifiedContext(t *testing.T) {
	var seen any
	pipeline := state.Sequence(
		AsStep(func(next ContextHandler) ContextHandler {
			return &passthroughHandler{next: next}
		}),
		state.Do(func(ctx context.Context) context.Context {
			seen = ctx.Value(testKey("bridged"))
			return ctx
		}),
	)
	state.Run(context.Background(), pipeline)
	require.Equal(t, "yes", seen, "downstream must observe the ctx the handler passed to next")
}

func TestAsStepContinuesWithUnmodifiedContext(t *testing.T) {
	downstreamRan := false
	pipeline := state.Sequence(
		AsStep(func(next ContextHandler) ContextHandler {
			return ContextHandlerFunc(func(ctx context.Context) { next.Handle(ctx) })
		}),
		state.Do(func(ctx context.Context) context.Context {
			downstreamRan = true
			return ctx
		}),
	)
	state.Run(context.Background(), pipeline)
	require.True(t, downstreamRan)
}
