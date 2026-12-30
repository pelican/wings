package docker

import (
	"context"
	"os"
	"strings"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/pelican/wings/environment"
	"github.com/pelican/wings/remote"
)

// defaultSignalTimeout is how long a process gets to shut down after a signal
// before it is killed.
const defaultSignalTimeout = 10 * time.Second

// OnBeforeStart run before the container starts and get the process
// configuration from the Panel. This is important since we use this to check
// configuration files as well as ensure we always have the latest version of
// an egg available for server processes.
//
// This process will also confirm that the server environment exists and is in
// a bootable state. This ensures that unexpected container deletion while Wings
// is running does not result in the server becoming un-bootable.
func (e *Environment) OnBeforeStart(ctx context.Context) error {
	// Always destroy and re-create the server container to ensure that synced data from the Panel is used.
	if _, err := e.client.ContainerRemove(ctx, e.Id, client.ContainerRemoveOptions{RemoveVolumes: true}); err != nil {
		if !cerrdefs.IsNotFound(err) {
			return errors.WrapIf(err, "environment/docker: failed to remove container during pre-boot")
		}
	}

	// The Create() function will check if the container exists in the first place, and if
	// so just silently return without an error. Otherwise, it will try to create the necessary
	// container and data storage directory.
	//
	// This won't actually run an installation process however, it is just here to ensure the
	// environment gets created properly if it is missing and the server is started. We're making
	// an assumption that all the files will still exist at this point.
	if err := e.Create(); err != nil {
		return err
	}

	return nil
}

// Start will start the server environment and begins piping output to the event
// listeners for the console. If a container does not exist, or needs to be
// rebuilt that will happen in the call to OnBeforeStart().
func (e *Environment) Start(ctx context.Context) error {
	sawError := false

	// If sawError is set to true there was an error somewhere in the pipeline that
	// got passed up, but we also want to ensure we set the server to be offline at
	// that point.
	defer func() {
		if sawError {
			// If we don't set it to stopping first, you'll trigger crash detection which
			// we don't want to do at this point since it'll just immediately try to do the
			// exact same action that lead to it crashing in the first place...
			e.SetState(environment.ProcessStoppingState)
			e.SetState(environment.ProcessOfflineState)
		}
	}()

	if c, err := e.ContainerInspect(ctx); err != nil {
		// Do nothing if the container is not found, we just don't want to continue
		// to the next block of code here. This check was inlined here to guard against
		// a nil-pointer when checking c.State below.
		if !cerrdefs.IsNotFound(err) {
			return errors.WrapIf(err, "environment/docker: failed to inspect container")
		}
	} else {
		// If the server is running update our internal state and continue on with the attach.
		if c.State.Running {
			e.SetState(environment.ProcessRunningState)
			e.applyCpuBurst(ctx)

			return e.Attach(ctx)
		}

		// Truncate the log file, so we don't end up outputting a bunch of useless log information
		// to the websocket and whatnot. Check first that the path and file exist before trying
		// to truncate them.
		if _, err := os.Stat(c.LogPath); err == nil {
			if err := os.Truncate(c.LogPath, 0); err != nil {
				return errors.Wrap(err, "environment/docker: failed to truncate instance logs")
			}
		}
	}

	e.SetState(environment.ProcessStartingState)

	// Set this to true for now, we will set it to false once we reach the
	// end of this chain.
	sawError = true

	// Run the before start function and wait for it to finish. This will validate that the container
	// exists on the system, and rebuild the container if that is required for server booting to
	// occur.
	if err := e.OnBeforeStart(ctx); err != nil {
		return errors.WrapIf(err, "environment/docker: failed to run pre-boot process")
	}

	// If we cannot start & attach to the container in 30 seconds something has gone
	// quite sideways, and we should stop trying to avoid a hanging situation.
	actx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()

	// You must attach to the instance _before_ you start the container. If you do this
	// in the opposite order you'll enter a deadlock condition where we're attached to
	// the instance successfully, but the container has already stopped and you'll get
	// the entire program into a very confusing state.
	//
	// By explicitly attaching to the instance before we start it, we can immediately
	// react to errors/output stopping/etc. when starting.
	if err := e.Attach(actx); err != nil {
		return errors.WrapIf(err, "environment/docker: failed to attach to container")
	}

	if _, err := e.client.ContainerStart(actx, e.Id, client.ContainerStartOptions{}); err != nil {
		return errors.WrapIf(err, "environment/docker: failed to start container")
	}
	e.applyCpuBurst(actx)

	// No errors, good to continue through.
	sawError = false
	return nil
}

// Stop stops the container that the server is running in. This will allow up to
// 30 seconds to pass before the container is forcefully terminated if we are
// trying to stop it without using a command sent into the instance.
//
// You most likely want to be using WaitForStop() rather than this function,
// since this will return as soon as the command is sent, rather than waiting
// for the process to be completed stopped.
func (e *Environment) Stop(ctx context.Context) error {
	return e.stop(ctx, defaultSignalTimeout)
}

// stop is Stop with the time a process that is stopped using a signal gets to
// shut down before it is killed.
func (e *Environment) stop(ctx context.Context, signalTimeout time.Duration) error {
	e.mu.RLock()
	s := e.meta.Stop
	e.mu.RUnlock()

	// A native "stop" as the Type field value will just skip over all of this
	// logic and end up only executing the container stop command (which may or
	// may not work as expected).
	if s.Type == "" || s.Type == remote.ProcessStopSignal {

		log.WithField("signal_value", s.Value).Debug("stopping server using signal")

		var signal string
		// Handle a few common cases, otherwise just fall through and use the default SIGKILL.
		switch strings.ToUpper(s.Value) {
		case "SIGABRT":
			signal = "SIGABRT"
		case "SIGINT", "C":
			signal = "SIGINT"
		case "SIGTERM":
			signal = "SIGTERM"
		default:
			signal = "SIGKILL"
		}
		return e.terminate(ctx, signal, signalTimeout)
	}

	// If the process is already offline don't switch it back to stopping. Just leave it how
	// it is and continue through to the stop handling for the process.
	// I'm not certain if this should still be here but it seems to work with it and without it so I leave it here.
	if e.st.Load() != environment.ProcessOfflineState {
		e.SetState(environment.ProcessStoppingState)
	}

	// Only attempt to send the stop command to the instance if we are actually attached to
	// the instance. If we are not for some reason, just send the container stop event.
	if e.IsAttached() && s.Type == remote.ProcessStopCommand {
		return e.SendCommand(s.Value)
	}

	if s.Type == "" {
		log.WithField("container_id", e.Id).Warn("no stop configuration detected for environment, using termination procedure")
	}

	// Allow the stop action to run for however long it takes, similar to executing a command
	// and using a different logic pathway to wait for the container to stop successfully.
	//
	// Using a negative timeout here will allow the container to stop gracefully,
	// rather than forcefully terminating it.  Value is in seconds, but -1 is
	// treated as indefinitely.
	timeout := -1
	if _, err := e.client.ContainerStop(ctx, e.Id, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
		// If the container does not exist just mark the process as stopped and return without
		// an error.
		if cerrdefs.IsNotFound(err) {
			e.SetStream(nil)
			e.SetState(environment.ProcessOfflineState)
			return nil
		}
		return errors.Wrap(err, "environment/docker: cannot stop container")
	}

	return nil
}

// WaitForStop attempts to gracefully stop a server using the defined stop
// command. If the server does not stop after seconds have passed, an error will
// be returned, or the instance will be terminated forcefully depending on the
// value of the second argument.
//
// Calls to Environment.Terminate() in this function use the context passed
// through since we don't want to prevent termination of the server instance
// just because the context.WithTimeout() has expired.
//
// A server that is stopped using a signal is killed after 10 seconds, or after
// signalTimeout if one is provided. Other servers have the whole duration.
func (e *Environment) WaitForStop(ctx context.Context, duration time.Duration, terminate bool, signalTimeout ...time.Duration) error {
	timeout := defaultSignalTimeout
	if len(signalTimeout) > 0 && signalTimeout[0] > 0 {
		timeout = signalTimeout[0]
	}

	tctx, cancel := context.WithTimeout(context.Background(), duration)
	defer cancel()

	// If the parent context is canceled, abort the timed context for termination.
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-tctx.Done():
			// When the timed context is canceled, terminate this routine since we no longer
			// need to worry about the parent routine being canceled.
			break
		}
	}()

	doTermination := func(s string) error {
		e.log().WithField("step", s).WithField("duration", duration).Warn("container stop did not complete in time, terminating process...")
		termCtx, termCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer termCancel()
		return e.Terminate(termCtx, "SIGKILL")
	}

	// We pass through the timed context for this stop action so that if one of the
	// internal docker calls fails to ever finish before we've exhausted the time limit
	// the resources get cleaned up, and the execution is stopped.
	if err := e.stop(tctx, timeout); err != nil {
		if terminate && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return doTermination("stop")
		}
		return err
	}

	// Block the return of this function until the container as been marked as no
	// longer running. If this wait does not end by the time seconds have passed,
	// attempt to terminate the container, or return an error.
	wait := e.client.ContainerWait(tctx, e.Id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	ok, errChan := wait.Result, wait.Error
	select {
	case <-ctx.Done():
		if err := ctx.Err(); err != nil {
			if terminate {
				return doTermination("parent-context")
			}
			return err
		}
	case err := <-errChan:
		// If the error stems from the container not existing there is no point in wasting
		// CPU time to then try and terminate it.
		if err == nil || cerrdefs.IsNotFound(err) {
			return nil
		}
		if terminate {
			if !errors.Is(err, context.DeadlineExceeded) {
				e.log().WithField("error", err).Warn("error while waiting for container stop; terminating process")
			}
			return doTermination("wait")
		}
		return errors.WrapIf(err, "environment/docker: error waiting on container to enter \"not-running\" state")
	case <-ok:
	}

	return nil
}

// Terminate forcefully terminates the container using the signal provided.
func (e *Environment) Terminate(ctx context.Context, signal string) error {
	return e.terminate(ctx, signal, defaultSignalTimeout)
}

// terminate sends the signal to the container, and kills it if it is still
// running after the timeout.
func (e *Environment) terminate(ctx context.Context, signal string, timeout time.Duration) error {
	c, err := e.ContainerInspect(ctx)
	if err != nil {
		// Treat missing containers as an okay error state, means it is obviously
		// already terminated at this point.
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		return errors.WithStack(err)
	}

	if !c.State.Running {
		// If the container is not running, but we're not already in a stopped state go ahead
		// and update things to indicate we should be completely stopped now. Set to stopping
		// first so crash detection is not triggered.
		if e.st.Load() != environment.ProcessOfflineState {
			e.SetState(environment.ProcessStoppingState)
			e.SetState(environment.ProcessOfflineState)
		}

		return nil
	}

	// We set it to stopping then offline to prevent crash detection from being triggered.
	e.SetState(environment.ProcessStoppingState)

	// Send the initial signal to the container.
	if _, err := e.client.ContainerKill(ctx, e.Id, client.ContainerKillOptions{Signal: signal}); err != nil && !cerrdefs.IsNotFound(err) {
		return errors.WithStack(err)
	}

	// Wait for up to the timeout, polling every 500ms, to check if the container has stopped.
	const checkInterval = 500 * time.Millisecond

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	timeLimit := time.After(timeout)

	for {
		select {
		case <-ticker.C:
			// Re-inspect the container to check its state.
			c, err := e.ContainerInspect(ctx)
			if err != nil {
				if cerrdefs.IsNotFound(err) {
					// Container is gone, consider it stopped.
					e.SetState(environment.ProcessOfflineState)
					return nil
				}
				return errors.WithStack(err)
			}

			if !c.State.Running {
				// Container has stopped, update the state and exit.
				e.SetState(environment.ProcessOfflineState)
				return nil
			}

		case <-timeLimit:
			// Timeout reached, send SIGKILL as a last resort.
			if _, err := e.client.ContainerKill(ctx, e.Id, client.ContainerKillOptions{Signal: "SIGKILL"}); err != nil && !cerrdefs.IsNotFound(err) {
				return errors.WithStack(err)
			}
			e.log().WithFields(log.Fields{
				"id": e.Id,
			}).Debug("Sent SIGKILL to container: graceful shutdown timed out")

			// Update state to offline after SIGKILL.
			e.SetState(environment.ProcessOfflineState)
			return nil
		}
	}
}
