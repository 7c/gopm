package snapshot

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/7c/gopm/internal/protocol"
)

func sampleProc(name, cmd string, status protocol.Status, inRestartDelay bool) protocol.ProcessInfo {
	return protocol.ProcessInfo{
		ID:             1,
		Name:           name,
		Command:        cmd,
		Args:           []string{"--port", "8080"},
		Cwd:            "/srv/" + name,
		Env:            map[string]string{"A": "1", "B": "2"},
		Status:         status,
		InRestartDelay: inRestartDelay,
		PID:            12345,
		CPU:            12.5,
		Memory:         42 * 1024 * 1024,
		Restarts:       3,
		CrashCount:     2,
		Uptime:         time.Now(),
		RestartPolicy:  protocol.DefaultRestartPolicy(),
		LogOut:         "/var/log/gopm/" + name + "-out.log",
		LogErr:         "/var/log/gopm/" + name + "-err.log",
		MaxLogSize:     100 * 1024 * 1024,
	}
}

func TestBuildApps_IgnoresVolatileFieldsAndCrashLoopFlip(t *testing.T) {
	p1 := sampleProc("api", "/srv/api", protocol.StatusOnline, false)
	p2 := sampleProc("worker", "/srv/worker", protocol.StatusOnline, false)

	_, hash1 := BuildApps([]protocol.ProcessInfo{p1, p2})

	// Reverse input order, bump volatile metrics/PID/restarts, and put api into
	// crash-loop restart delay (status=stopped, in_restart_delay=true) + worker errored.
	p1Loop := p1
	p1Loop.PID = 99999
	p1Loop.CPU = 99.9
	p1Loop.Memory = 999999999
	p1Loop.Restarts = 400
	p1Loop.CrashCount = 400
	p1Loop.Status = protocol.StatusStopped
	p1Loop.InRestartDelay = true

	p2Err := p2
	p2Err.PID = 0
	p2Err.Status = protocol.StatusErrored
	p2Err.LastExitCode = 1

	_, hash2 := BuildApps([]protocol.ProcessInfo{p2Err, p1Loop})
	if hash1 != hash2 {
		t.Fatalf("crash loop / volatile metrics changed snapshot hash: %s != %s", hash1, hash2)
	}

	// Explicitly stopping a process (status=stopped, in_restart_delay=false) MUST change hash.
	p1Stopped := p1
	p1Stopped.Status = protocol.StatusStopped
	p1Stopped.InRestartDelay = false
	_, hash3 := BuildApps([]protocol.ProcessInfo{p1Stopped, p2})
	if hash3 == hash1 {
		t.Fatalf("explicit stop should change snapshot hash")
	}
}

func TestStore_RecordDedupSeedAndRetentionPrune(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snapshots")
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	store := NewStore(dir, 30)
	store.now = func() time.Time { return now }

	// Initial empty list writes nothing.
	if snap, written, err := store.RecordIfChanged("start", "0.0.69", nil); err != nil || written || snap != nil {
		t.Fatalf("empty initial state should not write snapshot: snap=%v written=%v err=%v", snap, written, err)
	}

	// 1. Add api -> writes snapshot #1.
	p1 := sampleProc("api", "/srv/api", protocol.StatusOnline, false)
	s1, written, err := store.RecordIfChanged("start", "0.0.69", []protocol.ProcessInfo{p1})
	if err != nil || !written || s1 == nil {
		t.Fatalf("expected snapshot #1: written=%v err=%v", written, err)
	}

	// Verify file permissions are 0600 (env may contain secrets).
	fi, err := os.Stat(filepath.Join(dir, s1.ID+".json"))
	if err != nil {
		t.Fatalf("stat snapshot: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0600 {
		t.Errorf("snapshot file mode = %o, want 0600", perm)
	}

	// 2. Same process with different PID/restarts/in_restart_delay -> deduplicated (no write).
	now = now.Add(5 * time.Minute)
	p1Restart := p1
	p1Restart.PID = 54321
	p1Restart.Restarts = 99
	p1Restart.Status = protocol.StatusStopped
	p1Restart.InRestartDelay = true
	if _, written, err := store.RecordIfChanged("restart", "0.0.69", []protocol.ProcessInfo{p1Restart}); err != nil || written {
		t.Fatalf("unchanged desired state should not write snapshot: written=%v err=%v", written, err)
	}

	// 3. New Store instance (simulating daemon restart) seeds lastHash from disk -> still no duplicate.
	store2 := NewStore(dir, 30)
	store2.now = func() time.Time { return now }
	if _, written, err := store2.RecordIfChanged("resurrect", "0.0.69", []protocol.ProcessInfo{p1}); err != nil || written {
		t.Fatalf("reseeded store should not write duplicate: written=%v err=%v", written, err)
	}

	// 4. Advance 20 days, add worker -> writes snapshot #2; both within 30d so both remain.
	now = now.Add(20 * 24 * time.Hour)
	p2 := sampleProc("worker", "/srv/worker", protocol.StatusOnline, false)
	s2, written, err := store2.RecordIfChanged("start", "0.0.69", []protocol.ProcessInfo{p1, p2})
	if err != nil || !written || s2 == nil {
		t.Fatalf("expected snapshot #2: written=%v err=%v", written, err)
	}

	list, err := store2.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 snapshots, got %d (err=%v)", len(list), err)
	}
	if list[0].ID != s2.ID || list[1].ID != s1.ID {
		t.Errorf("unexpected order: %v", list)
	}

	// Verify symbolic Load references: latest, prev, prefix.
	gotLatest, _, err := store2.Load("latest")
	if err != nil || gotLatest.ID != s2.ID {
		t.Fatalf("Load(latest) = %v, err=%v", gotLatest, err)
	}
	gotPrev, _, err := store2.Load("prev")
	if err != nil || gotPrev.ID != s1.ID {
		t.Fatalf("Load(prev) = %v, err=%v", gotPrev, err)
	}
	gotPrefix, _, err := store2.Load(s1.ID[:16])
	if err != nil || gotPrefix.ID != s1.ID {
		t.Fatalf("Load(prefix) = %v, err=%v", gotPrefix, err)
	}

	// 5. Advance 15 more days (s1 is 35d old > 30d; s2 is 15d old <= 30d) -> stop api writes s3 and prunes s1.
	now = now.Add(15 * 24 * time.Hour)
	p1Stopped := p1
	p1Stopped.Status = protocol.StatusStopped
	p1Stopped.InRestartDelay = false
	s3, written, err := store2.RecordIfChanged("stop", "0.0.69", []protocol.ProcessInfo{p1Stopped, p2})
	if err != nil || !written || s3 == nil {
		t.Fatalf("expected snapshot #3: written=%v err=%v", written, err)
	}

	list, err = store2.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 snapshots after 30d prune (s3, s2), got %d: %+v", len(list), list)
	}
	if list[0].ID != s3.ID || list[1].ID != s2.ID {
		t.Errorf("expected [s3, s2], got [%s, %s]", list[0].ID, list[1].ID)
	}
	if list[0].OnlineCount != 1 || list[0].StoppedCount != 1 {
		t.Errorf("s3 counts = online:%d stopped:%d, want 1/1", list[0].OnlineCount, list[0].StoppedCount)
	}
}
