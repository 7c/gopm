package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/7c/gopm/internal/display"
	"github.com/spf13/cobra"
)

var killCmd = &cobra.Command{
	Use:   "kill",
	Short: "Kill the daemon",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		// Never auto-start a daemon just to kill it.
		c, err := tryClient()
		if err != nil {
			if jsonOutput {
				outputError("gopm daemon is not running")
			} else {
				fmt.Fprintln(os.Stderr, "gopm daemon is not running")
				os.Exit(1)
			}
		}

		daemonPID := readDaemonPID()
		resp, err := c.Send("kill", nil)
		c.Close()
		if err != nil {
			if jsonOutput {
				outputError("gopm daemon is not running")
			} else {
				fmt.Fprintln(os.Stderr, "gopm daemon is not running")
				os.Exit(1)
			}
		}

		var killResp struct {
			PID int `json:"pid"`
		}
		if resp != nil && json.Unmarshal(resp.Data, &killResp) == nil && killResp.PID > 0 {
			daemonPID = killResp.PID
		}

		// Wait for the daemon to finish stopping its children and exit so
		// callers (including systemd ExecStop and `gopm kill && gopm resurrect`)
		// do not race with teardown.
		waitForProcessExit(daemonPID, 30*time.Second)

		if jsonOutput {
			fmt.Println(`{"status":"stopped"}`)
			return
		}
		fmt.Printf("%s daemon %s\n", display.Bold("gopm"), display.Yellow("stopped"))
	},
}
