package test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDaemonShutdownWaitsForKillTimeoutAndEscalates reproduces a production
// shutdown bug: when a managed process ignores SIGTERM, gopm 0.0.62 exited
// immediately upon closing its listener, aborting shutdown() before kill_timeout elapsed, leaving the child running
// for systemd's 90s TimeoutStopSec, never writing "daemon stopped", and
// releasing daemon.lock early.
//
// This test also verifies that fixing synchronous shutdown does NOT overwrite
// dump.json with StatusStopped, so the next daemon startup resurrects every
// previously-online process.
func TestDaemonShutdownWaitsForKillTimeoutAndEscalates(t *testing.T) {
	env := NewTestEnv(t)

	// Start a stubborn process that traps and ignores SIGTERM, with a 2s kill timeout.
	env.MustGopm("start", env.TestappBin, "--name", "stubborn",
		"--kill-timeout", "2s", "--", "--trap-sigterm", "--run-forever")
	// Start a normal process that exits promptly on SIGTERM.
	env.MustGopm("start", env.TestappBin, "--name", "polite",
		"--kill-timeout", "2s", "--", "--run-forever")

	env.WaitForStatus("stubborn", "online", 5*time.Second)
	env.WaitForStatus("polite", "online", 5*time.Second)

	stubbornPID, err := strconv.Atoi(env.GetProcessField("stubborn", "pid"))
	if err != nil || stubbornPID <= 0 {
		t.Fatalf("invalid stubborn PID: %v", err)
	}
	politePID, err := strconv.Atoi(env.GetProcessField("polite", "pid"))
	if err != nil || politePID <= 0 {
		t.Fatalf("invalid polite PID: %v", err)
	}
	daemonPID := readPIDFile(t, filepath.Join(env.Home, "daemon.pid"))
	if daemonPID <= 0 {
		t.Fatalf("invalid daemon PID: %d", daemonPID)
	}

	// Send SIGTERM directly to the daemon (what systemd does on stop/restart).
	start := time.Now()
	if err := syscall.Kill(daemonPID, syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM to daemon %d: %v", daemonPID, err)
	}

	// Wait for the daemon process itself to exit.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(daemonPID, 0); err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	elapsed := time.Since(start)
	if err := syscall.Kill(daemonPID, 0); err == nil {
		t.Fatalf("daemon %d still alive after 10s", daemonPID)
	}

	// Daemon must have waited at least ~kill_timeout (2s) before exiting —
	// exiting immediately in <1.5s means Run() returned without waiting for shutdown().
	if elapsed < 1500*time.Millisecond {
		t.Errorf("daemon exited too fast (%s) — Run() did not wait for kill_timeout (2s)", elapsed)
	}
	t.Logf("daemon exited cleanly after %s", elapsed)

	// Both child processes must be dead (stubborn escalated to SIGKILL and reaped).
	if err := syscall.Kill(stubbornPID, 0); err == nil {
		_ = syscall.Kill(-stubbornPID, syscall.SIGKILL)
		t.Errorf("stubborn child PID %d survived daemon shutdown (SIGKILL escalation did not run)", stubbornPID)
	}
	if err := syscall.Kill(politePID, 0); err == nil {
		_ = syscall.Kill(-politePID, syscall.SIGKILL)
		t.Errorf("polite child PID %d survived daemon shutdown", politePID)
	}

	// Socket and PID file must both be cleaned up by the daemon.
	if _, err := os.Stat(filepath.Join(env.Home, "gopm.sock")); !os.IsNotExist(err) {
		t.Errorf("gopm.sock still exists after daemon shutdown")
	}
	if _, err := os.Stat(filepath.Join(env.Home, "daemon.pid")); !os.IsNotExist(err) {
		t.Errorf("daemon.pid still exists after daemon shutdown")
	}

	// daemon.log must record escalation and clean completion.
	logBytes, err := os.ReadFile(filepath.Join(env.Home, "daemon.log"))
	if err != nil {
		t.Fatalf("read daemon.log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "escalating to SIGKILL") {
		t.Errorf("daemon.log missing SIGKILL escalation entry:\n%s", logText)
	}
	if !strings.Contains(logText, "daemon stopped") {
		t.Errorf("daemon.log missing 'daemon stopped' entry:\n%s", logText)
	}

	// dump.json must still record BOTH processes as "online" (not clobbered to "stopped").
	dumpBytes, err := os.ReadFile(filepath.Join(env.Home, "dump.json"))
	if err != nil {
		t.Fatalf("read dump.json: %v", err)
	}
	var saved []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(dumpBytes, &saved); err != nil {
		t.Fatalf("parse dump.json: %v", err)
	}
	if len(saved) != 2 {
		t.Fatalf("expected 2 entries in dump.json, got %d: %s", len(saved), string(dumpBytes))
	}
	for _, s := range saved {
		if s.Status != "online" {
			t.Errorf("dump.json has %s status=%q, want online (shutdown clobbered saved state)", s.Name, s.Status)
		}
	}

	// Next daemon startup must auto-resurrect both processes back to online.
	env.MustGopm("ping")
	env.WaitForStatus("stubborn", "online", 5*time.Second)
	env.WaitForStatus("polite", "online", 5*time.Second)
}

// TestKillDoesNotAutoStartDaemon verifies that `gopm kill` never spawns a
// daemon when none is running (regression for kill.go calling newClient()).
func TestKillDoesNotAutoStartDaemon(t *testing.T) {
	env := NewTestEnv(t)

	_, stderr, code := env.Gopm("kill")
	if code == 0 {
		t.Fatalf("expected non-zero exit code when killing non-running daemon")
	}
	if !strings.Contains(strings.ToLower(stderr), "not running") {
		t.Errorf("expected 'not running' in stderr, got: %q", stderr)
	}
	if _, err := os.Stat(filepath.Join(env.Home, "daemon.pid")); !os.IsNotExist(err) {
		t.Errorf("gopm kill created daemon.pid — it auto-started a daemon")
	}
	if _, err := os.Stat(filepath.Join(env.Home, "gopm.sock")); !os.IsNotExist(err) {
		t.Errorf("gopm kill created gopm.sock — it auto-started a daemon")
	}
}

// TestResurrectRestoresMissingPIDFile verifies that if daemon.pid is deleted
// while a healthy daemon is running (e.g. a Type=forking systemd stop race),
// `gopm resurrect` restores daemon.pid without disturbing running children.
func TestResurrectRestoresMissingPIDFile(t *testing.T) {
	env := NewTestEnv(t)

	env.MustGopm("start", env.TestappBin, "--name", "keepalive", "--", "--run-forever")
	env.WaitForStatus("keepalive", "online", 5*time.Second)

	pidPath := filepath.Join(env.Home, "daemon.pid")
	daemonPID := readPIDFile(t, pidPath)
	if daemonPID <= 0 {
		t.Fatalf("missing daemon.pid")
	}
	childPIDBefore := env.GetProcessField("keepalive", "pid")

	// Simulate systemd deleting daemon.pid out from under the running daemon.
	if err := os.Remove(pidPath); err != nil {
		t.Fatalf("remove daemon.pid: %v", err)
	}

	env.MustGopm("resurrect")

	restoredPID := readPIDFile(t, pidPath)
	if restoredPID != daemonPID {
		t.Fatalf("daemon.pid after resurrect = %d, want %d", restoredPID, daemonPID)
	}
	childPIDAfter := env.GetProcessField("keepalive", "pid")
	if childPIDAfter != childPIDBefore {
		t.Errorf("child PID changed across resurrect: %s -> %s", childPIDBefore, childPIDAfter)
	}
}

// TestRebootWithStubbornProcessPreservesOnlineState verifies `gopm reboot --force`
// waits for SIGKILL escalation of a SIGTERM-trapping process and brings it back
// online with a new PID.
func TestRebootWithStubbornProcessPreservesOnlineState(t *testing.T) {
	env := NewTestEnv(t)

	env.MustGopm("start", env.TestappBin, "--name", "stubborn-rb",
		"--kill-timeout", "1s", "--", "--trap-sigterm", "--run-forever")
	env.WaitForStatus("stubborn-rb", "online", 5*time.Second)

	oldDaemonPID := readPIDFile(t, filepath.Join(env.Home, "daemon.pid"))
	oldChildPID, _ := strconv.Atoi(env.GetProcessField("stubborn-rb", "pid"))

	env.MustGopm("reboot", "--force")
	env.WaitForStatus("stubborn-rb", "online", 10*time.Second)

	newDaemonPID := readPIDFile(t, filepath.Join(env.Home, "daemon.pid"))
	newChildPID, _ := strconv.Atoi(env.GetProcessField("stubborn-rb", "pid"))

	if newDaemonPID == oldDaemonPID {
		t.Errorf("daemon PID unchanged after reboot: %d", newDaemonPID)
	}
	if newChildPID == oldChildPID || newChildPID <= 0 {
		t.Errorf("child PID after reboot = %d, old = %d", newChildPID, oldChildPID)
	}
	if err := syscall.Kill(oldChildPID, 0); err == nil {
		_ = syscall.Kill(-oldChildPID, syscall.SIGKILL)
		t.Errorf("old stubborn child PID %d still alive after reboot", oldChildPID)
	}
}
