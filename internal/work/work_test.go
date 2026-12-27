package work

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStopWaitsForWorkAndRefusesNewWork(t *testing.T) {
	t.Cleanup(Resume)

	request, ok := BeginRequest()
	require.True(t, ok)
	require.False(t, InBackground())
	require.False(t, Stop(), "expected a request to be waited for")

	release := make(chan struct{})
	finished := make(chan struct{})
	require.True(t, Go(func() { defer close(finished); <-release }))
	request()
	request()
	require.True(t, InBackground())
	require.False(t, Stop(), "expected work in the background to be waited for")

	close(release)
	<-finished
	require.Eventually(t, Stop, 5*time.Second, time.Millisecond)

	_, ok = Begin()
	require.False(t, ok)
	_, ok = BeginRequest()
	require.False(t, ok)
	require.False(t, Go(func() { t.Error("expected no work to start") }))

	Resume()
	done, ok := Begin()
	require.True(t, ok)
	done()
}
