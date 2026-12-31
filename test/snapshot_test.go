package test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

type snapshotSummaryJSON struct {
	ID           string `json:"id"`
	Trigger      string `json:"trigger"`
	ProcessCount int    `json:"process_count"`
	OnlineCount  int    `json:"online_count"`
	StoppedCount int    `json:"stopped_count"`
}

func listSnapshots(t *testing.T, env *TestEnv) []snapshotSummaryJSON {
	t.Helper()
	out := env.MustGopm("snapshot", "list", "--json")
	var list []snapshotSummaryJSON
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("snapshot list --json invalid: %v\n%s", err, out)
	}
	return list
}

func TestSnapshotIntegration_PerChangeAndCrashLoopZeroNoise(t *testing.T) {
	env := NewTestEnv(t)

	// 1. Start app1 (no config file -> snapshots enabled by default).
	env.MustGopm("start", env.TestappBin, "--name", "app1", "--", "--run-forever")
	env.WaitForStatus("app1", "online", 5*time.Second)

	snaps := listSnapshots(t, env)
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot after start app1, got %d: %+v", len(snaps), snaps)
	}
	if snaps[0].Trigger != "start" || snaps[0].ProcessCount != 1 || snaps[0].OnlineCount != 1 {
		t.Errorf("unexpected snapshot #1: %+v", snaps[0])
	}

	// 2. Restarting an already-online process must NOT create a new snapshot.
	env.MustGopm("restart", "app1")
	env.WaitForStatus("app1", "online", 5*time.Second)
	if got := listSnapshots(t, env); len(got) != 1 {
		t.Fatalf("no-op restart should not create snapshot, got %d", len(got))
	}

	// 3. Start a crash-looping process and verify repeated crash/restart cycles
	// produce ZERO extra snapshots beyond the initial `start`.
	env.MustGopm("start", env.TestappBin, "--name", "crashloop",
		"--autorestart", "always",
		"--restart-delay", "100ms",
		"--max-restarts", "50",
		"--min-uptime", "5s",
		"--", "--exit-after", "50ms", "--exit-code", "1")

	// Wait until crashloop has actually crashed and restarted several times.
	deadline := time.Now().Add(5 * time.Second)
	restarts := 0
	for time.Now().Before(deadline) {
		rStr := env.GetProcessField("crashloop", "restarts")
		if n, err := strconv.Atoi(rStr); err == nil && n >= 3 {
			restarts = n
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if restarts < 3 {
		t.Fatalf("expected crashloop to restart >= 3 times, got %d", restarts)
	}

	snaps = listSnapshots(t, env)
	if len(snaps) != 2 {
		t.Fatalf("crash-looping process (%d restarts) must not create extra snapshots; expected 2, got %d: %+v",
			restarts, len(snaps), snaps)
	}

	// 4. Stop crashloop -> 1 new snapshot (#3); stopping it again -> deduplicated (still 3).
	env.MustGopm("stop", "crashloop")
	env.WaitForStatus("crashloop", "stopped", 5*time.Second)
	snaps = listSnapshots(t, env)
	if len(snaps) != 3 || snaps[0].Trigger != "stop" || snaps[0].StoppedCount != 1 {
		t.Fatalf("expected 3 snapshots with latest stop (1 stopped), got %+v", snaps)
	}

	env.MustGopm("stop", "crashloop")
	if got := listSnapshots(t, env); len(got) != 3 {
		t.Fatalf("stopping an already-stopped process should not create snapshot, got %d", len(got))
	}

	// 5. Delete crashloop -> 1 new snapshot (#4).
	env.MustGopm("delete", "crashloop")
	snaps = listSnapshots(t, env)
	if len(snaps) != 4 || snaps[0].Trigger != "delete" || snaps[0].ProcessCount != 1 {
		t.Fatalf("expected 4 snapshots after delete, got %+v", snaps)
	}

	// 6. Verify `gopm snapshot show latest --json` returns valid rollback-ready JSON.
	showOut := env.MustGopm("snapshot", "show", "latest", "--json")
	var shown map[string]interface{}
	if err := json.Unmarshal([]byte(showOut), &shown); err != nil {
		t.Fatalf("snapshot show --json invalid: %v\n%s", err, showOut)
	}
	if shown["id"] != snaps[0].ID {
		t.Errorf("show latest id = %v, want %s", shown["id"], snaps[0].ID)
	}
}

func TestSnapshotIntegration_RollbackAndDryRun(t *testing.T) {
	env := NewTestEnv(t)

	// Target state: alpha (online) + beta (online).
	env.MustGopm("start", env.TestappBin, "--name", "alpha", "--", "--run-forever")
	env.WaitForStatus("alpha", "online", 5*time.Second)
	env.MustGopm("start", env.TestappBin, "--name", "beta", "--", "--run-forever")
	env.WaitForStatus("beta", "online", 5*time.Second)

	targetSnap := listSnapshots(t, env)[0].ID

	// Diverge from target state: stop beta, start gamma, delete alpha.
	env.MustGopm("stop", "beta")
	env.WaitForStatus("beta", "stopped", 5*time.Second)
	env.MustGopm("start", env.TestappBin, "--name", "gamma", "--", "--run-forever")
	env.WaitForStatus("gamma", "online", 5*time.Second)
	env.MustGopm("delete", "alpha")

	// Dry-run must preview add(alpha), start(beta), remove(gamma) without changing live state.
	dryOut := env.MustGopm("snapshot", "rollback", targetSnap, "--dry-run", "--json")
	var dryRes struct {
		SnapshotID string `json:"snapshot_id"`
		DryRun     bool   `json:"dry_run"`
		Actions    []struct {
			Name   string `json:"name"`
			Action string `json:"action"`
		} `json:"actions"`
	}
	if err := json.Unmarshal([]byte(dryOut), &dryRes); err != nil {
		t.Fatalf("dry-run JSON invalid: %v\n%s", err, dryOut)
	}
	if !dryRes.DryRun || dryRes.SnapshotID != targetSnap {
		t.Fatalf("unexpected dry-run header: %+v", dryRes)
	}
	gotActions := map[string]string{}
	for _, a := range dryRes.Actions {
		gotActions[a.Name] = a.Action
	}
	if gotActions["alpha"] != "add" || gotActions["beta"] != "start" || gotActions["gamma"] != "remove" {
		t.Fatalf("unexpected dry-run actions: %+v", gotActions)
	}

	// Verify live state was untouched by dry-run.
	if _, _, code := env.Gopm("isprocess", "alpha"); code == 0 {
		t.Fatal("dry-run should not have added alpha")
	}
	if _, _, code := env.Gopm("isrunning", "gamma"); code != 0 {
		t.Fatal("dry-run should not have stopped gamma")
	}

	// Execute real rollback.
	rbOut := env.MustGopm("snapshot", "rollback", targetSnap, "--json")
	var rbRes struct {
		DryRun  bool `json:"dry_run"`
		Actions []struct {
			Name   string `json:"name"`
			Action string `json:"action"`
			Error  string `json:"error"`
		} `json:"actions"`
	}
	if err := json.Unmarshal([]byte(rbOut), &rbRes); err != nil {
		t.Fatalf("rollback JSON invalid: %v\n%s", err, rbOut)
	}
	for _, a := range rbRes.Actions {
		if a.Error != "" {
			t.Fatalf("rollback action %s(%s) failed: %s", a.Action, a.Name, a.Error)
		}
	}

	// Verify live state matches targetSnap: alpha online, beta online, gamma gone.
	env.WaitForStatus("alpha", "online", 5*time.Second)
	env.WaitForStatus("beta", "online", 5*time.Second)
	if _, _, code := env.Gopm("isprocess", "gamma"); code == 0 {
		t.Fatal("gamma should have been removed by rollback")
	}
}

func TestSnapshotIntegration_DisabledInConfig(t *testing.T) {
	env := NewTestEnv(t)

	cfgPath := filepath.Join(env.Home, "gopm.config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"snapshots": null}`), 0644); err != nil {
		t.Fatal(err)
	}

	env.MustGopm("start", env.TestappBin, "--name", "nosnap", "--", "--run-forever")
	env.WaitForStatus("nosnap", "online", 5*time.Second)
	env.MustGopm("stop", "nosnap")
	env.MustGopm("delete", "nosnap")

	statusOut := env.MustGopm("status", "--json")
	var st map[string]interface{}
	if err := json.Unmarshal([]byte(statusOut), &st); err != nil {
		t.Fatalf("status --json invalid: %v", err)
	}
	if enabled, _ := st["snapshots_enabled"].(bool); enabled {
		t.Fatalf("expected snapshots_enabled=false when disabled in config:\n%s", statusOut)
	}

	if snaps := listSnapshots(t, env); len(snaps) != 0 {
		t.Fatalf("expected 0 snapshots when disabled, got %d", len(snaps))
	}
}
