package hostprobe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// installTool puts an executable shell script named name first on PATH and
// returns the file its helper PID is written to.
func installTool(t *testing.T, name, body string) (pidFile string) {
	t.Helper()
	dir := t.TempDir()
	pidFile = filepath.Join(dir, "helper.pid")
	script := "#!/bin/sh\nPIDFILE='" + pidFile + "'\n" + body
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return pidFile
}

func helperPID(t *testing.T, pidFile string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("tool never recorded its helper PID")
	return 0
}

func requireGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("helper process %d outlived the probe", pid)
}

func TestOutputReturnsStdoutOnly(t *testing.T) {
	installTool(t, "fake", "echo out\necho err >&2\n")
	got, err := Output(time.Minute, "fake", "--version")
	if err != nil || string(got) != "out\n" {
		t.Fatalf("got %q, %v; want stdout only", got, err)
	}
}

func TestCombinedOutputIncludesStderr(t *testing.T) {
	installTool(t, "fake", "echo err >&2\n")
	got, err := CombinedOutput(time.Minute, "fake")
	if err != nil || string(got) != "err\n" {
		t.Fatalf("got %q, %v; want the stderr line", got, err)
	}
}

func TestOutputReportsAFailingTool(t *testing.T) {
	installTool(t, "fake", "echo nope\nexit 3\n")
	var exitErr *exec.ExitError
	if got, err := Output(time.Minute, "fake"); !errors.As(err, &exitErr) || got != nil {
		t.Fatalf("got %q, %v; want the exit error and no output", got, err)
	}
}

// A tool that never answers is abandoned at its deadline, and its helper dies
// with the process group, so nothing outlives the probe.
func TestOutputKillsAHungToolAndItsHelperAtTheDeadline(t *testing.T) {
	pidFile := installTool(t, "fake", "sleep 30 &\necho $! > \"$PIDFILE\"\nwait\n")
	start := time.Now()
	got, err := Output(300*time.Millisecond, "fake")
	elapsed := time.Since(start)
	helper := helperPID(t, pidFile)

	if !errors.Is(err, context.DeadlineExceeded) || got != nil {
		t.Fatalf("got %q, %v; want a deadline error", got, err)
	}
	if !strings.Contains(err.Error(), "fake did not finish within 300ms") {
		t.Errorf("error does not name the tool and bound: %v", err)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Errorf("error dropped the underlying exit error: %v", err)
	}
	if limit := 300*time.Millisecond + WaitDelay + 3*time.Second; elapsed > limit {
		t.Fatalf("returned after %s, want under %s", elapsed, limit)
	}
	requireGone(t, helper)
}

// Once the tool prints and exits cleanly, a helper still holding its output
// neither extends the wait nor discards the answer, and does not outlive it.
func TestOutputKeepsTheAnswerWhenOnlyAHelperHoldsTheOutput(t *testing.T) {
	pidFile := installTool(t, "fake", "sleep 30 &\necho $! > \"$PIDFILE\"\necho 1.2.3\n")
	start := time.Now()
	got, err := Output(time.Minute, "fake")
	elapsed := time.Since(start)
	helper := helperPID(t, pidFile)

	if err != nil || string(got) != "1.2.3\n" {
		t.Fatalf("got %q, %v; want the version despite the helper", got, err)
	}
	if limit := WaitDelay + 3*time.Second; elapsed > limit {
		t.Fatalf("waited %s for a helper holding the output, want under %s", elapsed, limit)
	}
	requireGone(t, helper)
}

// The signal path (group killed, signal re-delivered, ignored signals left
// ignored) is exercised end to end by the internal/opencode probe tests, which
// run through this package.
