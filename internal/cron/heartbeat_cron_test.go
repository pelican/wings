package cron

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pelican/wings/remote"
)

type heartbeatPanel struct {
	ip     string
	status int
	calls  int
}

func (p *heartbeatPanel) ServeHTTP(rw http.ResponseWriter, _ *http.Request) {
	p.calls++
	if p.status != 0 {
		rw.WriteHeader(p.status)
		return
	}
	_, _ = rw.Write([]byte(`{"ip":"` + p.ip + `"}`))
}

// setupHeartbeat returns a job whose command records its arguments in a file, and exits
// with a failure for as long as the "fail" file exists next to it.
func setupHeartbeat(t *testing.T, panel *heartbeatPanel) (*heartbeatCron, func() []string, string) {
	t.Helper()
	s := httptest.NewServer(panel)
	t.Cleanup(s.Close)

	dir := t.TempDir()
	runs, fail := filepath.Join(dir, "runs"), filepath.Join(dir, "fail")
	script := filepath.Join(dir, "command")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho \"$#:$1\" >> '"+runs+"'\n[ ! -e '"+fail+"' ]\n"), 0o700))

	return &heartbeatCron{client: remote.New(s.URL), command: script, now: time.Now}, func() []string {
		b, _ := os.ReadFile(runs)
		return strings.Fields(string(b))
	}, fail
}

// runAt runs the job as if it is the given time.
func runAt(hc *heartbeatCron, at time.Time) {
	hc.now = func() time.Time { return at }
	hc.Run(context.Background())
}

func TestAddressChangeCommandRunsOncePerAddress(t *testing.T) {
	panel := &heartbeatPanel{ip: "203.0.113.9"}
	hc, runs, _ := setupHeartbeat(t, panel)
	now := time.Now()

	runAt(hc, now)
	runAt(hc, now.Add(time.Minute))
	assert.Equal(t, []string{"1:203.0.113.9"}, runs())

	panel.ip = "198.51.100.4"
	runAt(hc, now.Add(2*time.Minute))
	runAt(hc, now.Add(3*time.Minute))
	assert.Equal(t, []string{"1:203.0.113.9", "1:198.51.100.4"}, runs())
	assert.Equal(t, 4, panel.calls)
}

func TestAddressChangeCommandIsRetriedLessOften(t *testing.T) {
	panel := &heartbeatPanel{ip: "203.0.113.9"}
	hc, runs, fail := setupHeartbeat(t, panel)
	require.NoError(t, os.WriteFile(fail, nil, 0o600))

	start := time.Now()
	var ranAt []int
	for minute := 0; minute <= 150; minute++ {
		before := len(runs())
		runAt(hc, start.Add(time.Duration(minute)*time.Minute))
		if len(runs()) > before {
			ranAt = append(ranAt, minute)
		}
	}
	assert.Equal(t, []int{0, 5, 20, 80, 140}, ranAt)

	// Another address does not wait for the previous one.
	panel.ip = "198.51.100.4"
	require.NoError(t, os.Remove(fail))
	runAt(hc, start.Add(151*time.Minute))
	assert.Equal(t, "1:198.51.100.4", runs()[len(runs())-1])
	assert.True(t, hc.done)
}

func TestHeartbeatWithoutACommand(t *testing.T) {
	panel := &heartbeatPanel{ip: "203.0.113.9"}
	hc, runs, _ := setupHeartbeat(t, panel)
	hc.command = ""

	hc.Run(context.Background())
	assert.Equal(t, 1, panel.calls)
	assert.Empty(t, runs())
}

// A Panel that does not know about heartbeats is only asked again after a while.
func TestHeartbeatPausesOnAnUnsupportedPanel(t *testing.T) {
	panel := &heartbeatPanel{status: http.StatusNotFound}
	hc, runs, _ := setupHeartbeat(t, panel)
	now := time.Now()

	runAt(hc, now)
	runAt(hc, now.Add(59*time.Minute))
	assert.Equal(t, 1, panel.calls)

	panel.status, panel.ip = 0, "203.0.113.9"
	runAt(hc, now.Add(time.Hour))
	assert.Equal(t, 2, panel.calls)
	assert.Len(t, runs(), 1)
}

func TestHeartbeatKeepsTryingAfterAnError(t *testing.T) {
	panel := &heartbeatPanel{status: http.StatusBadGateway}
	hc, runs, _ := setupHeartbeat(t, panel)
	now := time.Now()

	runAt(hc, now)
	runAt(hc, now.Add(time.Minute))
	assert.Equal(t, 2, panel.calls)
	assert.Empty(t, runs())
}

// The wait before the next attempt starts when the command failed, not when it started.
func TestAddressChangeCommandRetryStartsAfterTheFailure(t *testing.T) {
	hc, _, fail := setupHeartbeat(t, &heartbeatPanel{ip: "203.0.113.9"})
	require.NoError(t, os.WriteFile(fail, nil, 0o600))

	start, calls := time.Now(), 0
	hc.now = func() time.Time {
		calls++
		return start.Add(time.Duration(calls) * time.Minute)
	}
	hc.Run(context.Background())
	assert.Equal(t, start.Add(time.Duration(calls)*time.Minute+addressCommandRetries[0]), hc.retryAt)
	assert.Greater(t, calls, 1)
}

// A process that the command leaves running does not make it fail.
func TestAddressChangeCommandMayLeaveAProcessRunning(t *testing.T) {
	setDuration(t, &commandWaitDelay, 50*time.Millisecond)
	hc, _, _ := setupHeartbeat(t, &heartbeatPanel{ip: "203.0.113.9"})
	require.NoError(t, os.WriteFile(hc.command, []byte("#!/bin/sh\nsleep 2 &\n"), 0o700))

	hc.Run(context.Background())
	assert.True(t, hc.done)
	assert.Zero(t, hc.failures)
}

// A command that takes too long is stopped together with the processes it started.
func TestAddressChangeCommandTimeoutStopsItsProcesses(t *testing.T) {
	setDuration(t, &addressCommandTimeout, 300*time.Millisecond)
	hc, _, _ := setupHeartbeat(t, &heartbeatPanel{ip: "203.0.113.9"})
	survived := filepath.Join(t.TempDir(), "survived")
	require.NoError(t, os.WriteFile(hc.command, []byte("#!/bin/sh\n(sleep 1; touch '"+survived+"') &\nwait\n"), 0o700))

	hc.Run(context.Background())
	assert.False(t, hc.done)
	assert.Equal(t, 1, hc.failures)
	time.Sleep(1200 * time.Millisecond)
	assert.NoFileExists(t, survived)
}

func setDuration(t *testing.T, d *time.Duration, value time.Duration) {
	t.Helper()
	previous := *d
	*d = value
	t.Cleanup(func() { *d = previous })
}
