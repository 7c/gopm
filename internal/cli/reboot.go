package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/7c/gopm/internal/display"
	"github.com/7c/gopm/internal/protocol"
	"github.com/spf13/cobra"
)

var rebootForce bool

var rebootCmd = &cobra.Command{
	Use:   "reboot",
	Short: "Restart the daemon (save, stop, exit, resurrect)",
	Long: `Restart the daemon while preserving all managed processes.

The daemon saves the current process list, stops all processes, and exits.
If gopm is installed as a systemd service, systemd restarts the daemon
automatically (within ~5 seconds) and this command waits until it is back.
Otherwise the CLI restarts it directly. On startup the daemon resurrects all
previously online processes.

Without systemd installed the daemon will not restart automatically.
Use --force to reboot anyway (the CLI will restart the daemon directly).`,
	Args: cobra.NoArgs,
	Run:  runReboot,
}

func init() {
	rebootCmd.Flags().BoolVarP(&rebootForce, "force", "f", false, "force reboot even without systemd")
}

func runReboot(cmd *cobra.Command, args []string) {
	if !isSystemdInstalled() && !rebootForce {
		exitError("systemd service not installed — daemon will not restart automatically. Use --force to reboot anyway")
	}

	c, err := newClient()
	if err != nil {
		outputError(fmt.Sprintf("cannot connect to daemon: %v", err))
	}

	// Read daemon PID so we can wait for the old process to truly exit.
	daemonPID := readDaemonPID()

	// Send reboot — daemon saves state (online), then stops processes and exits.
	if !jsonOutput {
		fmt.Printf("[1/2] %s and stopping processes...\n", display.Dim("Saving"))
	}
	resp, err := c.Send(protocol.MethodReboot, nil)
	if err != nil {
		outputError(fmt.Sprintf("reboot failed: %v", err))
	}
	if !resp.Success {
		outputError(resp.Error)
	}
	c.Close()

	// Wait for old daemon to fully exit (including kill_timeout escalation).
	waitForProcessExit(daemonPID, 30*time.Second)

	if isSystemdInstalled() {
		if !jsonOutput {
			fmt.Printf("[2/2] Waiting for %s to restart daemon...\n", display.Bold("systemd"))
		}
		if ping := waitForNewDaemon(daemonPID, 30*time.Second); ping != nil {
			if jsonOutput {
				outputJSON(ping.raw)
				return
			}
			fmt.Printf("%s daemon rebooted (PID: %s, version: %s)\n",
				display.Bold("gopm"),
				display.Cyan(fmt.Sprintf("%d", ping.PID)),
				display.Dim(ping.Version))
			return
		}
		if jsonOutput {
			fmt.Println(`{"status":"rebooting","restart":"systemd"}`)
			return
		}
		fmt.Printf("Daemon exited — %s has not restarted it yet (check: systemctl status gopm)\n", display.Bold("systemd"))
		return
	}

	// No systemd — restart the daemon ourselves.
	if !jsonOutput {
		fmt.Printf("[2/2] %s daemon and restoring processes...\n", display.Dim("Starting"))
	}
	c2, err := newClient()
	if err != nil {
		outputError(fmt.Sprintf("failed to start new daemon: %v", err))
	}
	defer c2.Close()

	if jsonOutput {
		resp, err := c2.Send(protocol.MethodPing, nil)
		if err != nil {
			outputError(fmt.Sprintf("failed to ping new daemon: %v", err))
		}
		outputJSON(resp.Data)
		return
	}

	fmt.Printf("%s daemon rebooted\n", display.Bold("gopm"))
}

type daemonPingResult struct {
	protocol.PingResult
	raw json.RawMessage
}

// waitForNewDaemon polls tryClient()+ping until a daemon with PID != oldPID
// answers, or until timeout elapses.
func waitForNewDaemon(oldPID int, timeout time.Duration) *daemonPingResult {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := tryClient()
		if err == nil {
			resp, err := c.Send(protocol.MethodPing, nil)
			c.Close()
			if err == nil && resp.Success {
				var pr protocol.PingResult
				if json.Unmarshal(resp.Data, &pr) == nil && pr.PID > 0 && pr.PID != oldPID {
					return &daemonPingResult{PingResult: pr, raw: resp.Data}
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return nil
}

// readDaemonPID reads the daemon PID from the PID file.
func readDaemonPID() int {
	data, err := os.ReadFile(protocol.PIDFilePath())
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return pid
}

// waitForProcessExit polls until a process no longer exists.
func waitForProcessExit(pid int, timeout time.Duration) {
	if pid == 0 {
		time.Sleep(1 * time.Second)
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if err != nil {
			return // process is gone
		}
		time.Sleep(100 * time.Millisecond)
	}
}
