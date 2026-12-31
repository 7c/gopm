package daemon

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"

	"github.com/7c/gopm/internal/protocol"
	"github.com/7c/gopm/internal/snapshot"
)

// initSnapshots sets up the per-change snapshot store if enabled, prunes
// expired snapshots, seeds the dedup hash from disk, and captures an initial
// startup baseline if processes already exist and no snapshots exist yet.
func (d *Daemon) initSnapshots() {
	if d.resolved == nil || !d.resolved.SnapshotsEnabled {
		return
	}
	store := snapshot.NewStore(d.resolved.SnapshotsDir, d.resolved.SnapshotsRetentionDays)
	if pruned, err := store.Prune(); err != nil {
		slog.Warn("snapshot prune on startup failed", "dir", store.Dir(), "error", err)
	} else if pruned > 0 {
		slog.Info("pruned expired snapshots on startup", "removed", pruned, "retention_days", store.RetentionDays())
	}
	if err := store.SeedFromDisk(); err != nil {
		slog.Warn("snapshot seed on startup failed", "dir", store.Dir(), "error", err)
	}
	d.snapshotStore = store

	// Record an initial baseline if processes were resurrected and no matching
	// snapshot exists yet (no-op if unchanged or empty).
	d.recordSnapshot("startup")
}

// recordSnapshot writes a change snapshot if and only if snapshots are enabled
// and the canonical desired process set differs from the last snapshot.
// Must ONLY be called from explicit user/operator mutation paths — never from
// supervisor crash/restart loops or autoSave.
func (d *Daemon) recordSnapshot(trigger string) {
	if d.snapshotStore == nil || d.shuttingDown.Load() {
		return
	}
	d.mu.RLock()
	infos := make([]protocol.ProcessInfo, 0, len(d.processes))
	for _, p := range d.processes {
		infos = append(infos, p.Info())
	}
	d.mu.RUnlock()

	snap, written, err := d.snapshotStore.RecordIfChanged(trigger, Version, infos)
	if err != nil {
		slog.Error("failed to record process snapshot", "trigger", trigger, "error", err)
		return
	}
	if written && snap != nil {
		slog.Info("process snapshot recorded",
			"id", snap.ID, "trigger", snap.Trigger, "processes", snap.ProcessCount)
	}
}

// snapshotReader returns the active snapshot store, or a read-only store
// pointed at the configured/default snapshots directory when snapshots are
// disabled (allowing rollback from existing files).
func (d *Daemon) snapshotReader() *snapshot.Store {
	if d.snapshotStore != nil {
		return d.snapshotStore
	}
	dir := filepath.Join(d.home, "snapshots")
	days := 30
	if d.resolved != nil {
		if d.resolved.SnapshotsDir != "" {
			dir = d.resolved.SnapshotsDir
		}
		if d.resolved.SnapshotsRetentionDays > 0 {
			days = d.resolved.SnapshotsRetentionDays
		}
	}
	return snapshot.NewStore(dir, days)
}

func (d *Daemon) handleRollback(params json.RawMessage) protocol.Response {
	var rp protocol.RollbackParams
	if err := json.Unmarshal(params, &rp); err != nil {
		return errorResponse("invalid rollback params: " + err.Error())
	}
	if rp.SnapshotRef == "" {
		return errorResponse("snapshot_ref is required")
	}

	store := d.snapshotReader()
	snap, _, err := store.Load(rp.SnapshotRef)
	if err != nil {
		return errorResponse(err.Error())
	}

	// Capture current processes snapshot for diffing.
	d.mu.RLock()
	curByName := make(map[string]protocol.ProcessInfo, len(d.processes))
	for name, p := range d.processes {
		curByName[name] = p.Info()
	}
	d.mu.RUnlock()

	wantByName := make(map[string]snapshot.AppEntry, len(snap.Apps))
	for _, app := range snap.Apps {
		wantByName[app.Name] = app
	}

	// Plan removals in deterministic order.
	var removeNames []string
	for name := range curByName {
		if _, ok := wantByName[name]; !ok {
			removeNames = append(removeNames, name)
		}
	}
	sort.Strings(removeNames)

	type plannedOp struct {
		name   string
		action string
		detail string
		app    snapshot.AppEntry
	}
	var ops []plannedOp

	for _, name := range removeNames {
		ops = append(ops, plannedOp{
			name:   name,
			action: "remove",
			detail: "not present in snapshot",
		})
	}

	// Plan adds, updates, starts, stops, and unchanged entries in sorted order.
	sortedApps := make([]snapshot.AppEntry, len(snap.Apps))
	copy(sortedApps, snap.Apps)
	sort.Slice(sortedApps, func(i, j int) bool {
		return sortedApps[i].Name < sortedApps[j].Name
	})

	for _, app := range sortedApps {
		cur, exists := curByName[app.Name]
		if !exists {
			act := "add"
			detail := "start from snapshot"
			if app.Status == snapshot.DesiredStopped {
				act = "add_stopped"
				detail = "register stopped from snapshot"
			}
			ops = append(ops, plannedOp{name: app.Name, action: act, detail: detail, app: app})
			continue
		}

		curEntry := snapshot.ProcessToAppEntry(cur)
		if !curEntry.ConfigEqual(app) {
			act := "update"
			detail := "config changed; recreate and start"
			if app.Status == snapshot.DesiredStopped {
				act = "update_stopped"
				detail = "config changed; recreate stopped"
			}
			ops = append(ops, plannedOp{name: app.Name, action: act, detail: detail, app: app})
			continue
		}

		if app.Status == snapshot.DesiredStopped {
			if cur.Status != protocol.StatusStopped || cur.InRestartDelay {
				ops = append(ops, plannedOp{name: app.Name, action: "stop", detail: "snapshot status is stopped", app: app})
			} else {
				ops = append(ops, plannedOp{name: app.Name, action: "unchanged", detail: "already stopped", app: app})
			}
		} else {
			if cur.Status != protocol.StatusOnline {
				ops = append(ops, plannedOp{name: app.Name, action: "start", detail: "snapshot status is online", app: app})
			} else {
				ops = append(ops, plannedOp{name: app.Name, action: "unchanged", detail: "already online", app: app})
			}
		}
	}

	if rp.DryRun {
		actions := make([]protocol.RollbackAction, 0, len(ops))
		for _, op := range ops {
			actions = append(actions, protocol.RollbackAction{
				Name:   op.name,
				Action: op.action,
				Detail: op.detail,
			})
		}
		return successResponse(protocol.RollbackResult{
			SnapshotID: snap.ID,
			DryRun:     true,
			Actions:    actions,
		})
	}

	// Preserve current state before mutating so the rollback itself is reversible.
	d.recordSnapshot("pre-rollback")

	actions := make([]protocol.RollbackAction, 0, len(ops))
	for _, op := range ops {
		res := protocol.RollbackAction{
			Name:   op.name,
			Action: op.action,
			Detail: op.detail,
		}
		switch op.action {
		case "remove":
			d.removeProcessByName(op.name, "rollback-removed")
		case "add":
			if _, err := d.startProcessWithReason(op.app.ToStartParams(), "rollback"); err != nil {
				res.Error = err.Error()
			}
		case "add_stopped":
			d.registerStoppedProcess(op.app.ToStartParams(), "rolled back (stopped)")
		case "update":
			d.removeProcessByName(op.name, "rollback-update")
			if _, err := d.startProcessWithReason(op.app.ToStartParams(), "rollback"); err != nil {
				res.Error = err.Error()
			}
		case "update_stopped":
			d.removeProcessByName(op.name, "rollback-update")
			d.registerStoppedProcess(op.app.ToStartParams(), "rolled back (stopped)")
		case "stop":
			if p := d.findProcess(op.name); p != nil {
				if err := p.Stop("rolled back (stopped)"); err != nil {
					res.Error = err.Error()
				}
			}
		case "start":
			if p := d.findProcess(op.name); p != nil {
				p.Stop("rollback-start")
				p.mu.Lock()
				p.info.Restarts = 0
				p.mu.Unlock()
				p.CloseLogWriters()
				if err := p.Start("rollback"); err != nil {
					p.MarkExited(-1, protocol.StatusErrored)
					p.SetReason(fmt.Sprintf("rollback start failed: %v", err))
					res.Error = err.Error()
				} else {
					go d.monitor(p)
				}
			}
		case "unchanged":
			// nothing to do
		}
		actions = append(actions, res)
	}

	if err := d.SaveState(); err != nil {
		slog.Error("auto-save failed after rollback", "error", err)
	}
	d.recordSnapshot("rollback")

	return successResponse(protocol.RollbackResult{
		SnapshotID: snap.ID,
		DryRun:     false,
		Actions:    actions,
	})
}

func (d *Daemon) removeProcessByName(name, reason string) {
	d.mu.RLock()
	p, ok := d.processes[name]
	d.mu.RUnlock()
	if !ok || p == nil {
		return
	}
	p.Stop(reason)
	p.CloseLogWriters()
	d.mu.Lock()
	delete(d.processes, name)
	delete(d.snapshots, name)
	d.mu.Unlock()
}

func (d *Daemon) registerStoppedProcess(params protocol.StartParams, reason string) {
	d.mu.Lock()
	id := d.nextID
	d.nextID++
	proc := NewProcess(id, params)
	proc.info.Status = protocol.StatusStopped
	proc.info.StatusReason = reason
	proc.info.PID = 0
	d.processes[proc.info.Name] = proc
	d.mu.Unlock()
}
