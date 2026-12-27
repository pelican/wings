package cron

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/apex/log"

	"github.com/pelican/wings/remote"
)

const (
	// unsupportedRetry is how long to wait before trying again when the Panel is too
	// old to know about heartbeats.
	unsupportedRetry = time.Hour
)

var (
	// addressCommandTimeout is how long the address change command may take.
	addressCommandTimeout = 5 * time.Minute
	// commandWaitDelay is how long to wait for its output after it exited.
	commandWaitDelay = 10 * time.Second
)

// addressCommandRetries is how long to wait after each failure of the address change
// command in a row. The last one repeats. Certificate authorities only allow a few
// failed attempts per hour.
var addressCommandRetries = []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour}

type heartbeatCron struct {
	client remote.Client
	// command is the program to run with the address of this node when it changes.
	command string
	now     func() time.Time

	// pausedUntil is set while the Panel does not support heartbeats.
	pausedUntil time.Time
	// failing is set while heartbeats fail, so that only the first failure is an error.
	failing bool

	// address is the last one the Panel saw. The command has succeeded for it if done
	// is set, and otherwise failed the given number of times.
	address  string
	done     bool
	failures int
	retryAt  time.Time
}

// Run sends a heartbeat to the Panel, and runs the address change command if the Panel
// saw a different address than before.
func (hc *heartbeatCron) Run(ctx context.Context) {
	l := log.WithFields(log.Fields{"subsystem": "cron", "cron": "heartbeat"})
	if hc.now().Before(hc.pausedUntil) {
		return
	}

	address, err := hc.client.SendHeartbeat(ctx)
	if err != nil {
		if rerr := remote.AsRequestError(err); rerr != nil && rerr.StatusCode() == http.StatusNotFound {
			hc.pausedUntil = hc.now().Add(unsupportedRetry)
			l.Debug("the Panel does not support heartbeats, trying again later")
			return
		}
		// A Panel that is down for a while should not fill the log.
		if hc.failing {
			l.WithField("error", err).Debug("failed to send heartbeat to Panel")
		} else {
			l.WithField("error", err).Warn("failed to send heartbeat to Panel")
		}
		hc.failing = true
		return
	}
	hc.failing = false

	if address != hc.address {
		l.WithFields(log.Fields{"address": address, "previous": hc.address}).Info("the Panel sees this node at a new address")
		hc.address, hc.done, hc.failures, hc.retryAt = address, false, 0, time.Time{}
	}
	if hc.command == "" || hc.done || hc.now().Before(hc.retryAt) {
		return
	}

	l = l.WithFields(log.Fields{"address": address, "command": hc.command})
	l.Info("running the address change command")
	cmdCtx, cancel := context.WithTimeout(ctx, addressCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, hc.command, address)
	// The command gets its own process group, so that a timeout also stops the processes
	// it started. They would otherwise still be running when the command is retried.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// Don't wait forever for a child process that keeps the output open. If the command
	// itself succeeded, that is reported as ErrWaitDelay.
	cmd.WaitDelay = commandWaitDelay
	if out, err := cmd.CombinedOutput(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		wait := addressCommandRetries[min(hc.failures, len(addressCommandRetries)-1)]
		hc.failures++
		hc.retryAt = hc.now().Add(wait)
		l.WithFields(log.Fields{"error": err, "output": lastBytes(out, 2048), "retry_in": wait.String()}).Error("the address change command failed")
		return
	}
	hc.done = true
}

func lastBytes(b []byte, n int) string {
	return strings.TrimSpace(string(b[max(0, len(b)-n):]))
}
