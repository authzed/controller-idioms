package spawn

import (
	"context"
	"sync"
)

// Run runs a child controller until ctx is cancelled, and returns only once
// the child has finished shutting down: its queue drained and the caches it
// opened closed.
type Run func(ctx context.Context)

// Go starts run in its own goroutine and returns the Child that controls it.
// run's context carries parent's values but not its cancellation: the start
// func given to NewChildren is handed the reconcile pass's context, which ends with the pass, and a child
// must outlive the pass that started it. Only Stop ends run (Teardown, a
// restart, or Registry.StopAll at shutdown). Stop cancels run's context and
// waits for run to return, or for Stop's own context to end, whichever comes
// first. Stop is idempotent and safe to call concurrently.
func Go(parent context.Context, run Run) Child {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent)) //nolint:gosec // G118: cancel is kept in the Child and called by Stop
	g := &goroutineChild{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(g.done)
		run(ctx)
	}()
	return g
}

type goroutineChild struct {
	cancelOnce sync.Once
	cancel     context.CancelFunc
	done       chan struct{}
}

func (g *goroutineChild) Stop(ctx context.Context) {
	g.cancelOnce.Do(g.cancel)
	select {
	case <-g.done:
	case <-ctx.Done():
	}
}
