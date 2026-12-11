package idiomtest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/authzed/controller-idioms/events"
	"github.com/authzed/controller-idioms/queue"
)

func TestFixtureRecordsEvents(t *testing.T) {
	f := New(t)

	f.Run(events.Warning("Bad", "bad %s", "input"), queue.Done).RequireDone(t)

	require.Equal(t, "Warning Bad bad input", <-f.Recorder().Events)
}
