package server

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/environment"
	"github.com/pelican/wings/internal/work"
)

// stateEnvironment reports a fixed process state. Calls to any other method of
// the embedded nil environment.ProcessEnvironment panic.
type stateEnvironment struct {
	environment.ProcessEnvironment
	state string
}

func (e *stateEnvironment) State() string { return e.state }

func newTransferLockServer(t *testing.T, state string) *Server {
	t.Helper()
	s, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Environment = &stateEnvironment{state: state}
	return s
}

// TestLockForIncomingTransferExcludesPowerActions checks that a transfer holds
// the power lock while it runs, so no start can begin, and that the server is
// released again afterwards.
func TestLockForIncomingTransferExcludesPowerActions(t *testing.T) {
	s := newTransferLockServer(t, environment.ProcessOfflineState)

	release, err := s.LockForIncomingTransfer()
	if err != nil {
		t.Fatalf("LockForIncomingTransfer() returned unexpected error: %v", err)
	}
	if !s.IsTransferring() || !s.ExecutingPowerAction() {
		t.Fatal("expected the server to be transferring and its power lock held")
	}
	if err := s.HandlePowerAction(PowerActionStart); !errors.Is(err, ErrServerIsTransferring) {
		t.Fatalf("expected a start during the transfer to be refused, got %v", err)
	}
	if _, err := s.LockForIncomingTransfer(); err == nil {
		t.Fatal("expected a second transfer to be refused")
	}

	release()
	if s.ExecutingPowerAction() {
		t.Fatal("expected release to free the power lock")
	}
}

// TestLockForIncomingTransferWaitsForNoPowerAction checks that a power action
// already holding the lock, such as a start still in its pre-boot steps while
// the process is offline, refuses the transfer.
func TestLockForIncomingTransferWaitsForNoPowerAction(t *testing.T) {
	s := newTransferLockServer(t, environment.ProcessOfflineState)
	if err := s.powerLock.Acquire(); err != nil {
		t.Fatal(err)
	}
	defer s.powerLock.Release()

	if _, err := s.LockForIncomingTransfer(); err == nil {
		t.Fatal("expected the transfer to be refused while a power action holds the lock")
	}
	if s.IsTransferring() {
		t.Fatal("a refused transfer must not mark the server as transferring")
	}
}

// TestLockForIncomingTransferRefusesBusyServer checks the server states that
// refuse a transfer, and that each leaves the power lock free.
func TestLockForIncomingTransferRefusesBusyServer(t *testing.T) {
	cases := map[string]struct {
		state string
		setup func(*Server)
		want  error
	}{
		"running":      {state: environment.ProcessRunningState, want: ErrIsRunning},
		"starting":     {state: environment.ProcessStartingState, want: ErrIsRunning},
		"installing":   {state: environment.ProcessOfflineState, setup: func(s *Server) { s.installing.Store(true) }, want: ErrServerIsInstalling},
		"restoring":    {state: environment.ProcessOfflineState, setup: func(s *Server) { s.SetRestoring(true) }, want: ErrServerIsRestoring},
		"transferring": {state: environment.ProcessOfflineState, setup: func(s *Server) { s.SetTransferring(true) }, want: ErrServerIsTransferring},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTransferLockServer(t, tc.state)
			if tc.setup != nil {
				tc.setup(s)
			}
			if _, err := s.LockForIncomingTransfer(); !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}
			if s.ExecutingPowerAction() {
				t.Fatal("a refused transfer must release the power lock")
			}
		})
	}
}

// TestPowerActionsAreRefusedBeforeRestart checks that a power action does not
// start once Wings is about to restart, because it would be interrupted.
func TestPowerActionsAreRefusedBeforeRestart(t *testing.T) {
	s := newTransferLockServer(t, environment.ProcessOfflineState)
	if !work.Stop() {
		t.Fatal("expected nothing to be running")
	}
	defer work.Resume()
	if err := s.HandlePowerAction(PowerActionStart); !errors.Is(err, ErrRestarting) {
		t.Fatalf("expected the start to be refused, got %v", err)
	}
}

// TestStartAfterCrashWaitsForRestart checks that a server that crashes right before
// Wings restarts is saved as running, so that Wings starts it once it is back, and
// is started here when Wings doesn't restart after all.
func TestStartAfterCrashWaitsForRestart(t *testing.T) {
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthenticationToken = "test-token"
	cfg.System.RootDirectory = t.TempDir()
	config.Set(cfg)
	s := newTransferLockServer(t, environment.ProcessRunningState)
	manager := NewEmptyManager(nil)
	manager.Put([]*Server{s})
	s.Environment = &stateEnvironment{state: environment.ProcessOfflineState}
	if !work.Stop() {
		t.Fatal("expected nothing to be running")
	}
	t.Cleanup(work.Resume)

	result := make(chan error, 1)
	go func() { result <- s.startAfterCrash() }()
	deadline := time.Now().Add(5 * time.Second)
	for !s.startPending.Load() {
		if time.Now().After(deadline) {
			t.Fatal("expected the start to wait")
		}
		time.Sleep(time.Millisecond)
	}
	if err := manager.PersistStates(); err != nil {
		t.Fatal(err)
	}
	states, err := manager.ReadStates()
	if err != nil {
		t.Fatal(err)
	}
	if st := states[s.ID()]; st != environment.ProcessRunningState {
		t.Fatalf("expected the server to be saved as running, got %q", st)
	}

	// The start is tried again, and refused by a transfer in this test.
	s.SetTransferring(true)
	work.Resume()
	select {
	case err := <-result:
		if !errors.Is(err, ErrServerIsTransferring) {
			t.Fatalf("expected the start to be tried again, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected the start to be tried again")
	}
	if s.startPending.Load() {
		t.Fatal("expected no start to be pending")
	}
}
