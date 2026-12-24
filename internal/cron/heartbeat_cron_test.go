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

	return &heartbeatCron{client: remote.New(s.URL), command: script}, func() []string {
		b, _ := os.ReadFile(runs)
		return strings.Fields(string(b))
	}, fail
}

func TestAddressChangeCommandRunsOncePerAddress(t *testing.T) {
	panel := &heartbeatPanel{ip: "203.0.113.9"}
	hc, runs, _ := setupHeartbeat(t, panel)
	now := time.Now()

	hc.Run(context.Background(), now)
	hc.Run(context.Background(), now.Add(time.Minute))
	assert.Equal(t, []string{"1:203.0.113.9"}, runs())

	panel.ip = "198.51.100.4"
	hc.Run(context.Background(), now.Add(2*time.Minute))
	hc.Run(context.Background(), now.Add(3*time.Minute))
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
		hc.Run(context.Background(), start.Add(time.Duration(minute)*time.Minute))
		if len(runs()) > before {
			ranAt = append(ranAt, minute)
		}
	}
	assert.Equal(t, []int{0, 5, 20, 80, 140}, ranAt)

	// Another address does not wait for the previous one.
	panel.ip = "198.51.100.4"
	require.NoError(t, os.Remove(fail))
	hc.Run(context.Background(), start.Add(151*time.Minute))
	assert.Equal(t, "1:198.51.100.4", runs()[len(runs())-1])
	assert.True(t, hc.done)
}

func TestHeartbeatWithoutACommand(t *testing.T) {
	panel := &heartbeatPanel{ip: "203.0.113.9"}
	hc, runs, _ := setupHeartbeat(t, panel)
	hc.command = ""

	hc.Run(context.Background(), time.Now())
	assert.Equal(t, 1, panel.calls)
	assert.Empty(t, runs())
}

// A Panel that does not know about heartbeats is only asked again after a while.
func TestHeartbeatPausesOnAnUnsupportedPanel(t *testing.T) {
	panel := &heartbeatPanel{status: http.StatusNotFound}
	hc, runs, _ := setupHeartbeat(t, panel)
	now := time.Now()

	hc.Run(context.Background(), now)
	hc.Run(context.Background(), now.Add(59*time.Minute))
	assert.Equal(t, 1, panel.calls)

	panel.status, panel.ip = 0, "203.0.113.9"
	hc.Run(context.Background(), now.Add(time.Hour))
	assert.Equal(t, 2, panel.calls)
	assert.Len(t, runs(), 1)
}

func TestHeartbeatKeepsTryingAfterAnError(t *testing.T) {
	panel := &heartbeatPanel{status: http.StatusBadGateway}
	hc, runs, _ := setupHeartbeat(t, panel)
	now := time.Now()

	hc.Run(context.Background(), now)
	hc.Run(context.Background(), now.Add(time.Minute))
	assert.Equal(t, 2, panel.calls)
	assert.Empty(t, runs())
}
