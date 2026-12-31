package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/7c/gopm/internal/config"
	"github.com/7c/gopm/internal/display"
	"github.com/7c/gopm/internal/protocol"
	"github.com/7c/gopm/internal/snapshot"
	"github.com/spf13/cobra"
)

var snapshotRollbackDryRun bool

var snapshotCmd = &cobra.Command{
	Use:     "snapshot",
	Aliases: []string{"snapshots"},
	Short:   "List, inspect, or roll back process state snapshots",
	Long: `Inspect and roll back automatic per-change process state snapshots.

By default, GoPM saves a rollback-ready JSON snapshot in $GOPM_HOME/snapshots/
whenever a user mutation (start, stop, delete, restart from stopped, resurrect,
rollback) changes the managed process set or desired run states, retaining
snapshots for 30 days. Crash/restart loops never trigger snapshots.

Subcommands:
  list                        List saved snapshots (default)
  show <id|latest|prev>       Inspect a snapshot's metadata and processes
  rollback <id|latest|prev>   Reconcile the daemon back to a snapshot`,
	Args: cobra.NoArgs,
	Run:  runSnapshotList,
}

var snapshotListCmd = &cobra.Command{
	Use:   "list",
	Short: "List saved process snapshots (newest first)",
	Args:  cobra.NoArgs,
	Run:   runSnapshotList,
}

var snapshotShowCmd = &cobra.Command{
	Use:   "show <id|latest|prev>",
	Short: "Show details of a saved process snapshot",
	Args:  cobra.ExactArgs(1),
	Run:   runSnapshotShow,
}

var snapshotRollbackCmd = &cobra.Command{
	Use:   "rollback <id|latest|prev>",
	Short: "Roll back managed processes to a saved snapshot",
	Long: `Reconcile the running daemon back to a saved process snapshot.

Stops and removes processes not in the snapshot, adds missing processes,
recreates processes whose configuration changed, and aligns each process's
running/stopped state with the snapshot. Before mutating anything, GoPM records
a pre-rollback snapshot so the rollback itself can be reversed.

Pass --dry-run to preview the planned actions without changing any processes.`,
	Args: cobra.ExactArgs(1),
	Run:  runSnapshotRollback,
}

func init() {
	snapshotRollbackCmd.Flags().BoolVar(&snapshotRollbackDryRun, "dry-run", false, "preview rollback actions without modifying any processes")
	snapshotCmd.AddCommand(snapshotListCmd, snapshotShowCmd, snapshotRollbackCmd)
}

func loadSnapshotStore() (*snapshot.Store, *config.Resolved) {
	home := protocol.GopmHome()
	result, err := config.Load(home, configFlag)
	if err != nil {
		exitError(err.Error())
	}
	resolved, _, err := config.Resolve(result.Config, home)
	if err != nil {
		exitError(err.Error())
	}
	dir := resolved.SnapshotsDir
	if dir == "" {
		dir = filepath.Join(home, "snapshots")
	}
	days := resolved.SnapshotsRetentionDays
	if days <= 0 {
		days = 30
	}
	return snapshot.NewStore(dir, days), resolved
}

func runSnapshotList(cmd *cobra.Command, args []string) {
	store, resolved := loadSnapshotStore()
	summaries, err := store.List()
	if err != nil {
		exitError(err.Error())
	}

	if jsonOutput {
		data, _ := json.MarshalIndent(summaries, "", "  ")
		fmt.Println(string(data))
		return
	}

	if len(summaries) == 0 {
		if !resolved.SnapshotsEnabled {
			fmt.Printf("No snapshots found in %s (snapshots disabled in config)\n", store.Dir())
		} else {
			fmt.Printf("No snapshots found in %s\n", store.Dir())
		}
		return
	}

	fmt.Printf("%s (%s, retention %dd)\n\n", display.Bold("Process Snapshots"), store.Dir(), store.RetentionDays())
	fmt.Printf("%-44s %-12s %-10s %-14s %s\n",
		display.Bold("ID"),
		display.Bold("TRIGGER"),
		display.Bold("PROCS"),
		display.Bold("ONLINE/STOP"),
		display.Bold("SIZE"))
	for _, s := range summaries {
		fmt.Printf("%-44s %-12s %-10d %-14s %s\n",
			s.ID,
			s.Trigger,
			s.ProcessCount,
			fmt.Sprintf("%d/%d", s.OnlineCount, s.StoppedCount),
			protocol.FormatBytes(uint64(s.SizeBytes)))
	}
}

func runSnapshotShow(cmd *cobra.Command, args []string) {
	store, _ := loadSnapshotStore()
	snap, path, err := store.Load(args[0])
	if err != nil {
		exitError(err.Error())
	}

	if jsonOutput {
		data, _ := json.MarshalIndent(snap, "", "  ")
		fmt.Println(string(data))
		return
	}

	fmt.Printf("%s  %s\n", display.Bold("Snapshot:"), snap.ID)
	fmt.Printf("%s      %s\n", display.Bold("File:"), path)
	fmt.Printf("%s   %s\n", display.Bold("Created:"), snap.CreatedAt.Format("2006-01-02 15:04:05 UTC"))
	fmt.Printf("%s   %s\n", display.Bold("Trigger:"), snap.Trigger)
	if snap.GoPMVersion != "" {
		fmt.Printf("%s   %s\n", display.Bold("Version:"), snap.GoPMVersion)
	}
	fmt.Printf("%s      %s\n", display.Bold("Hash:"), snap.Hash)
	fmt.Printf("%s %d\n\n", display.Bold("Processes:"), len(snap.Apps))

	if len(snap.Apps) == 0 {
		fmt.Println("(empty process list)")
		return
	}

	fmt.Printf("%-24s %-10s %s\n", display.Bold("NAME"), display.Bold("STATUS"), display.Bold("COMMAND"))
	for _, app := range snap.Apps {
		cmdStr := app.Command
		if app.Interpreter != "" {
			cmdStr = app.Interpreter + " " + cmdStr
		}
		if len(app.Args) > 0 {
			cmdStr += " " + strings.Join(app.Args, " ")
		}
		st := display.Green(app.Status)
		if app.Status == snapshot.DesiredStopped {
			st = display.Yellow(app.Status)
		}
		fmt.Printf("%-24s %-10s %s\n", app.Name, st, cmdStr)
	}
}

func runSnapshotRollback(cmd *cobra.Command, args []string) {
	c, err := newClient()
	if err != nil {
		exitError(err.Error())
	}
	defer c.Close()

	params := protocol.RollbackParams{
		SnapshotRef: args[0],
		DryRun:      snapshotRollbackDryRun,
	}
	resp, err := c.Send(protocol.MethodRollback, params)
	if err != nil {
		exitError(err.Error())
	}
	if !resp.Success {
		exitError(resp.Error)
	}

	var result protocol.RollbackResult
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		exitError(fmt.Sprintf("failed to parse rollback response: %v", err))
	}

	if jsonOutput {
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(data))
		return
	}

	header := fmt.Sprintf("Rolled back to snapshot %s", result.SnapshotID)
	if result.DryRun {
		header = fmt.Sprintf("Dry run — rollback to snapshot %s", result.SnapshotID)
	}
	fmt.Println(display.Bold(header))

	if len(result.Actions) == 0 {
		fmt.Println("  (no processes to change)")
		return
	}

	hasErr := false
	for _, a := range result.Actions {
		tag := strings.ToUpper(a.Action)
		switch a.Action {
		case "unchanged":
			tag = display.Dim(tag)
		case "remove", "stop":
			tag = display.Yellow(tag)
		default:
			tag = display.Green(tag)
		}
		if a.Error != "" {
			hasErr = true
			fmt.Printf("  %-16s %-22s %s (%s)\n", display.Red("FAIL "+a.Action), a.Name, a.Detail, a.Error)
		} else {
			fmt.Printf("  %-16s %-22s %s\n", tag, a.Name, a.Detail)
		}
	}
	if hasErr {
		os.Exit(1)
	}
}
