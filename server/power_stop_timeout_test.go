package server

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/pelican/wings/environment"
)

// stopTestEnvironment records how long a server gets to shut down after a signal.
type stopTestEnvironment struct {
	environment.ProcessEnvironment
	duration      time.Duration
	signalTimeout time.Duration
}

func (e *stopTestEnvironment) WaitForStop(_ context.Context, duration time.Duration, _ bool, signalTimeout ...time.Duration) error {
	e.duration = duration
	e.signalTimeout = signalTimeout[0]
	return nil
}

func TestStopTimeout(t *testing.T) {
	stop := func(t *testing.T, power func(s *Server) error) *stopTestEnvironment {
		t.Helper()
		s, err := New(nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.CtxCancel)
		env := &stopTestEnvironment{}
		s.Environment = env
		if err := power(s); err != nil {
			t.Fatal(err)
		}
		if env.duration != 10*time.Minute {
			t.Errorf("expected the stop to wait 10 minutes, got %s", env.duration)
		}
		return env
	}

	for name, tc := range map[string]struct {
		seconds  int
		expected time.Duration
	}{
		"nothing sent":     {0, 0},
		"negative":         {-5, 0},
		"shorter":          {3, 3 * time.Second},
		"longer":           {120, 2 * time.Minute},
		"over the maximum": {601, 10 * time.Minute},
		"overflow":         {math.MaxInt, 10 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			env := stop(t, func(s *Server) error { return s.HandlePowerActionWithStopTimeout(PowerActionStop, tc.seconds) })
			if env.signalTimeout != tc.expected {
				t.Errorf("expected %s, got %s", tc.expected, env.signalTimeout)
			}
		})
	}

	t.Run("without a timeout", func(t *testing.T) {
		env := stop(t, func(s *Server) error { return s.HandlePowerAction(PowerActionStop, 30) })
		if env.signalTimeout != 0 {
			t.Errorf("expected the default, got %s", env.signalTimeout)
		}
	})
}
