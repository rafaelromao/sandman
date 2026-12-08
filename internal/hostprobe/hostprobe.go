// Package hostprobe runs the short, synchronous host-tool probes that
// `sandman init`, `sandman run` and `sandman review` make before doing any
// work (for example `opencode --version`). One boundary owns the cleanup so a
// hung or misbehaving tool cannot delay them past the caller's deadline.
//
// Each probe runs in its own process group. The group is killed when the
// deadline elapses, when an operator signal arrives, or when the probe does
// not finish cleanly, so no process in it outlives the call. WaitDelay bounds
// the pipe draining after the tool exits, so a helper that kept stdout or
// stderr open cannot extend the wait. A clean exit that only a helper held
// open still returns the tool's output.
//
// It mirrors the role of internal/atomicfs and internal/paths: a tiny
// utility package shared across the rest of the repo, kept apart so neither
// internal/opencode nor internal/scaffold has to import the other.
package hostprobe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// WaitDelay bounds pipe draining after a probe exits or its process group is
// killed, so a helper that escaped the group or outlived the probe while
// holding its output cannot extend the wait.
const WaitDelay = time.Second

// redeliveryGrace is how long the probe pauses after re-delivering an
// operator signal. Delivery to the process is asynchronous, so without a
// handler the process dies during the pause instead of resuming the caller.
// A caller with a handler pays the pause once, after the operator already
// asked to stop.
const redeliveryGrace = 100 * time.Millisecond

// operatorSignals are the signals that stop sandman from a terminal or a
// supervisor. The probe watches them because its own process group receives
// neither a terminal Ctrl-C nor the hangup when the terminal closes.
var operatorSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// Output runs name with args and returns its standard output. The probe is
// abandoned, and its process group killed, after timeout.
//
// An operator signal that arrives during the probe is re-delivered once the
// probe's process group is gone. A caller that registered its own handler
// before probing therefore receives that signal twice.
func Output(timeout time.Duration, name string, args ...string) ([]byte, error) {
	return run(timeout, false, name, args)
}

// CombinedOutput is Output for tools that print their version on standard
// error, such as `java -version`.
func CombinedOutput(timeout time.Duration, name string, args ...string) ([]byte, error) {
	return run(timeout, true, name, args)
}

func run(timeout time.Duration, combined bool, name string, args []string) ([]byte, error) {
	label := strings.Join(append([]string{name}, args...), " ")
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	stopWatching := cancelOnOperatorSignal(cancel)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = WaitDelay
	var out []byte
	var err error
	if combined {
		out, err = cmd.CombinedOutput()
	} else {
		out, err = cmd.Output()
	}
	sig := stopWatching()
	if (err != nil || sig != nil) && cmd.Process != nil {
		// Cancel only runs on timeout or interrupt. This also stops a helper
		// that kept its output open past WaitDelay, outlived a failed probe,
		// or was still running when a signal arrived just after the probe
		// exited.
		_ = killGroup(cmd)
	}
	if sig != nil {
		// Re-deliver the signal now that the group is gone; without a handler
		// of its own, the process dies shortly after.
		if s, ok := sig.(syscall.Signal); ok {
			_ = syscall.Kill(os.Getpid(), s)
			time.Sleep(redeliveryGrace)
		}
		return nil, errors.Join(fmt.Errorf("%s interrupted by %v", label, sig), err)
	}
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// The tool answered and exited cleanly; only a helper held its output
		// open, so what it printed is still valid.
		err = nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%s did not finish within %s (context: %w): %w", label, timeout, ctxErr, err)
		}
		return nil, err
	}
	return out, nil
}

// killGroup kills the process group the probe leads, including members that
// outlived the probe process itself. It is harmless if the group is already
// gone.
func killGroup(cmd *exec.Cmd) error {
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// cancelOnOperatorSignal calls cancel when an operator signal arrives. The
// returned stop ends the watch and reports the signal that arrived, if any.
// Signals the process ignores are not watched, so they stay ignored.
func cancelOnOperatorSignal(cancel context.CancelFunc) (stop func() os.Signal) {
	var watched []os.Signal
	for _, sig := range operatorSignals {
		if !signal.Ignored(sig) {
			watched = append(watched, sig)
		}
	}
	if len(watched) == 0 {
		return func() os.Signal { return nil }
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, watched...)
	done, finished := make(chan struct{}), make(chan struct{})
	var received os.Signal
	go func() {
		defer close(finished)
		select {
		case received = <-signals:
			cancel()
		case <-done:
		}
	}()
	return func() os.Signal {
		close(done)
		<-finished
		signal.Stop(signals)
		if received == nil {
			select {
			case received = <-signals:
			default:
			}
		}
		return received
	}
}
