//go:build dsk

package dsk

import (
	"context"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
)

// LogErrorHandlers replaces utilruntime.ErrorHandlers with one handler that
// logs through tb.Logf, and restores the original handlers in tb.Cleanup.
//
// Use it in tests that run inside a testing/synctest bubble. The default
// handlers include a rate limiter that remembers the real time when the
// package was initialized. The bubble's clock starts in 2000, so the first
// utilruntime.HandleError in a bubble sleeps for decades of virtual time.
//
// Do not use LogErrorHandlers in parallel tests: do not call t.Parallel in a
// test that calls it, or in any other test of its package.
// utilruntime.ErrorHandlers is a package global, read without a lock, and
// goroutines that can call HandleError should stop before the test's cleanups
// run.
// Handlers can run after the test ends, from goroutines that outlive it, so
// the handler logs only while tb.Context, if tb has one, is live.
func LogErrorHandlers(tb interface {
	Logf(string, ...any)
	Cleanup(func())
},
) {
	live := func() bool { return true }
	if c, ok := tb.(interface{ Context() context.Context }); ok {
		ctx := c.Context()
		live = func() bool { return ctx.Err() == nil }
	}
	orig := utilruntime.ErrorHandlers
	utilruntime.ErrorHandlers = []utilruntime.ErrorHandler{
		func(_ context.Context, err error, msg string, keysAndValues ...any) {
			switch {
			case !live():
			case len(keysAndValues) > 0:
				tb.Logf("utilruntime.HandleError: %s: %v %v", msg, err, keysAndValues)
			default:
				tb.Logf("utilruntime.HandleError: %s: %v", msg, err)
			}
		},
	}
	tb.Cleanup(func() { utilruntime.ErrorHandlers = orig })
}
