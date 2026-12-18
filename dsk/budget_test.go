//go:build dsk

package dsk_test

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/util/workqueue"

	dsk "github.com/authzed/controller-idioms/dsk"
)

// A watch event that never arrives fails Tick after the wait budget, naming
// the event that is owed.
func TestWaitBudget_FatalNamesOwedEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ftb := &fakeTB{ctx: t.Context()}
		d := dsk.New(ftb, dsk.WithWaitBudget(time.Minute))
		dsk.ExportExpectEvent(d, cmGVR, "default")

		start := time.Now()
		d.Tick()

		if !ftb.hasFatal() {
			t.Fatal("expected Fatal when the wait budget runs out")
		}
		msg := ftb.lastMessage()
		for _, want := range []string{"waited 1m0s for watch events", "pendingAnyEvent", "configmaps"} {
			if !strings.Contains(msg, want) {
				t.Errorf("fatal message %q does not contain %q", msg, want)
			}
		}
		if waited := time.Since(start); waited != time.Minute {
			t.Errorf("waited %v, want 1m", waited)
		}
	})
}

// A queue item that a Drained queue never reconciles fails Tick after the
// wait budget, naming the item.
func TestWaitBudget_FatalNamesOwedQueueItems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ftb := &fakeTB{ctx: t.Context()}
		d := dsk.New(ftb, dsk.WithWaitBudget(time.Minute))
		q := d.NewRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{Name: "stuckq"}, dsk.Drained())
		defer q.ShutDown()
		q.Add("stuck-key")

		d.Tick()

		if !ftb.hasFatal() {
			t.Fatal("expected Fatal when the wait budget runs out")
		}
		msg := ftb.lastMessage()
		for _, want := range []string{"waited 1m0s", "stuckq", "queued=[stuck-key]"} {
			if !strings.Contains(msg, want) {
				t.Errorf("fatal message %q does not contain %q", msg, want)
			}
		}
	})
}

// HandleError's default handlers include a backoff stamped with real time at
// init; inside a bubble its first call would sleep for years of virtual time.
// LogErrorHandlers replaces it. Not parallel: ErrorHandlers is a package global.
func TestLogErrorHandlers_DoesNotSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dsk.LogErrorHandlers(t)
		start := time.Now()
		for range 3 {
			utilruntime.HandleError(errors.New("boom"))
		}
		if waited := time.Since(start); waited >= time.Second {
			t.Fatalf("HandleError slept %v of virtual time, want < 1s", waited)
		}
	})
}
