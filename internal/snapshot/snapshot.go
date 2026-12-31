package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/7c/gopm/internal/protocol"
)

// SchemaVersion is the current on-disk snapshot format version.
const SchemaVersion = 1

// DesiredStatus values stored per app in a snapshot.
const (
	DesiredOnline  = "online"
	DesiredStopped = "stopped"
)

// AppEntry describes a single managed process in a snapshot.
// Its JSON fields match the ecosystem config schema (`apps` array works directly
// with `gopm import` / `gopm start <file>`), plus `status` ("online" or
// "stopped") so rollback can restore the exact desired run state.
type AppEntry struct {
	Name         string            `json:"name"`
	Command      string            `json:"command"`
	Args         []string          `json:"args,omitempty"`
	Cwd          string            `json:"cwd,omitempty"`
	Interpreter  string            `json:"interpreter,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	AutoRestart  string            `json:"autorestart,omitempty"`
	MaxRestarts  *int              `json:"max_restarts,omitempty"`
	MinUptime    string            `json:"min_uptime,omitempty"`
	RestartDelay string            `json:"restart_delay,omitempty"`
	ExpBackoff   bool              `json:"exp_backoff,omitempty"`
	MaxDelay     string            `json:"max_delay,omitempty"`
	KillTimeout  string            `json:"kill_timeout,omitempty"`
	LogOut       string            `json:"log_out,omitempty"`
	LogErr       string            `json:"log_err,omitempty"`
	MaxLogSize   string            `json:"max_log_size,omitempty"`
	Status       string            `json:"status"`
}

// ToStartParams converts an AppEntry into daemon StartParams.
func (a AppEntry) ToStartParams() protocol.StartParams {
	var args []string
	if len(a.Args) > 0 {
		args = make([]string, len(a.Args))
		copy(args, a.Args)
	}
	var env map[string]string
	if len(a.Env) > 0 {
		env = make(map[string]string, len(a.Env))
		for k, v := range a.Env {
			env[k] = v
		}
	}
	var maxR *int
	if a.MaxRestarts != nil {
		v := *a.MaxRestarts
		maxR = &v
	}
	return protocol.StartParams{
		Command:      a.Command,
		Name:         a.Name,
		Args:         args,
		Cwd:          a.Cwd,
		Interpreter:  a.Interpreter,
		Env:          env,
		AutoRestart:  a.AutoRestart,
		MaxRestarts:  maxR,
		MinUptime:    a.MinUptime,
		RestartDelay: a.RestartDelay,
		ExpBackoff:   a.ExpBackoff,
		MaxDelay:     a.MaxDelay,
		KillTimeout:  a.KillTimeout,
		LogOut:       a.LogOut,
		LogErr:       a.LogErr,
		MaxLogSize:   a.MaxLogSize,
	}
}

// ConfigEqual reports whether two AppEntry values have identical persistent
// process configuration (ignoring desired Status).
func (a AppEntry) ConfigEqual(b AppEntry) bool {
	aa := a
	bb := b
	aa.Status = ""
	bb.Status = ""
	ba, err1 := json.Marshal(aa)
	bb2, err2 := json.Marshal(bb)
	if err1 != nil || err2 != nil {
		return false
	}
	return string(ba) == string(bb2)
}

// Snapshot is a point-in-time record of managed process definitions and desired states.
type Snapshot struct {
	Version      int        `json:"version"`
	ID           string     `json:"id"`
	CreatedAt    time.Time  `json:"created_at"`
	Trigger      string     `json:"trigger"`
	GoPMVersion  string     `json:"gopm_version,omitempty"`
	Hash         string     `json:"hash"`
	ProcessCount int        `json:"process_count"`
	Apps         []AppEntry `json:"apps"`
}

// Summary holds lightweight metadata for listing snapshots.
type Summary struct {
	ID           string    `json:"id"`
	Path         string    `json:"path"`
	CreatedAt    time.Time `json:"created_at"`
	Trigger      string    `json:"trigger"`
	Hash         string    `json:"hash"`
	ProcessCount int       `json:"process_count"`
	OnlineCount  int       `json:"online_count"`
	StoppedCount int       `json:"stopped_count"`
	SizeBytes    int64     `json:"size_bytes"`
}

// DesiredStatus classifies a ProcessInfo's intended run state.
// A process in restart delay or errored state still has desired state "online"
// because the operator did not stop it; only an explicit stopped state outside
// restart delay maps to "stopped".
func DesiredStatus(p protocol.ProcessInfo) string {
	if p.Status == protocol.StatusStopped && !p.InRestartDelay {
		return DesiredStopped
	}
	return DesiredOnline
}

// ProcessToAppEntry converts a ProcessInfo into a canonical AppEntry.
func ProcessToAppEntry(p protocol.ProcessInfo) AppEntry {
	entry := AppEntry{
		Name:        p.Name,
		Command:     p.Command,
		Cwd:         p.Cwd,
		Interpreter: p.Interpreter,
		Status:      DesiredStatus(p),
	}
	if len(p.Args) > 0 {
		entry.Args = make([]string, len(p.Args))
		copy(entry.Args, p.Args)
	}
	if len(p.Env) > 0 {
		entry.Env = make(map[string]string, len(p.Env))
		for k, v := range p.Env {
			entry.Env[k] = v
		}
	}

	rp := p.RestartPolicy
	if rp.AutoRestart != "" {
		entry.AutoRestart = string(rp.AutoRestart)
	}
	mr := rp.MaxRestarts
	entry.MaxRestarts = &mr
	if rp.MinUptime.Duration > 0 {
		entry.MinUptime = rp.MinUptime.Duration.String()
	}
	if rp.RestartDelay.Duration > 0 {
		entry.RestartDelay = rp.RestartDelay.Duration.String()
	}
	entry.ExpBackoff = rp.ExpBackoff
	if rp.MaxDelay.Duration > 0 {
		entry.MaxDelay = rp.MaxDelay.Duration.String()
	}
	if rp.KillTimeout.Duration > 0 {
		entry.KillTimeout = rp.KillTimeout.Duration.String()
	}
	if p.LogOut != "" {
		entry.LogOut = p.LogOut
	}
	if p.LogErr != "" {
		entry.LogErr = p.LogErr
	}
	if p.MaxLogSize > 0 {
		entry.MaxLogSize = protocol.FormatSize(p.MaxLogSize)
	}
	return entry
}

// BuildApps converts a set of ProcessInfo values into a deterministically
// sorted slice of AppEntry values and computes their canonical SHA-256 hash.
// Volatile runtime fields (PID, CPU, memory, uptime, restarts, exit codes,
// listeners, counters) are excluded so crash/restart loops produce the exact
// same hash.
func BuildApps(infos []protocol.ProcessInfo) ([]AppEntry, string) {
	sorted := make([]protocol.ProcessInfo, len(infos))
	copy(sorted, infos)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})

	apps := make([]AppEntry, 0, len(sorted))
	for _, p := range sorted {
		apps = append(apps, ProcessToAppEntry(p))
	}

	canonical, _ := json.Marshal(apps)
	sum := sha256.Sum256(canonical)
	return apps, hex.EncodeToString(sum[:])
}

// Store manages reading, writing, deduplicating, and pruning snapshot files in
// a directory.
type Store struct {
	dir           string
	retentionDays int
	mu            sync.Mutex
	lastHash      string
	seeded        bool
	now           func() time.Time
}

// NewStore creates a Store rooted at dir with retentionDays (defaults to 30 if <= 0).
func NewStore(dir string, retentionDays int) *Store {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	return &Store{
		dir:           dir,
		retentionDays: retentionDays,
		now:           time.Now,
	}
}

// Dir returns the snapshot directory path.
func (s *Store) Dir() string { return s.dir }

// RetentionDays returns the configured retention period in days.
func (s *Store) RetentionDays() int { return s.retentionDays }

// SeedFromDisk loads the newest snapshot's hash into memory so daemon restarts
// do not write duplicate snapshots when nothing has changed.
func (s *Store) SeedFromDisk() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seedLocked()
}

func (s *Store) seedLocked() error {
	s.seeded = true
	summaries, err := s.listLocked()
	if err != nil {
		return err
	}
	if len(summaries) > 0 {
		s.lastHash = summaries[0].Hash
	}
	return nil
}

// RecordIfChanged writes a new snapshot file if and only if the canonical
// process definitions and desired states differ from the last recorded
// snapshot. Returns (snapshot, true, nil) when a new file was written, or
// (nil, false, nil) when unchanged.
func (s *Store) RecordIfChanged(trigger, gopmVersion string, infos []protocol.ProcessInfo) (*Snapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.seeded {
		_ = s.seedLocked()
	}

	apps, hash := BuildApps(infos)

	// Avoid writing an empty baseline snapshot if no snapshot has ever existed.
	if s.lastHash == "" && len(apps) == 0 {
		return nil, false, nil
	}
	if s.lastHash != "" && hash == s.lastHash {
		return nil, false, nil
	}

	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, false, fmt.Errorf("create snapshot dir: %w", err)
	}

	ts := s.now().UTC()
	trig := sanitizeTrigger(trigger)
	id := fmt.Sprintf("%s_%s_%s", ts.Format("2006-01-02T15-04-05.000Z"), trig, hash[:8])

	snap := &Snapshot{
		Version:      SchemaVersion,
		ID:           id,
		CreatedAt:    ts,
		Trigger:      trig,
		GoPMVersion:  gopmVersion,
		Hash:         hash,
		ProcessCount: len(apps),
		Apps:         apps,
	}

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return nil, false, fmt.Errorf("marshal snapshot: %w", err)
	}
	data = append(data, '\n')

	finalPath := filepath.Join(s.dir, id+".json")
	if err := writeFileAtomic(finalPath, data, 0600); err != nil {
		return nil, false, fmt.Errorf("write snapshot: %w", err)
	}

	s.lastHash = hash
	_, _ = s.pruneLocked()
	return snap, true, nil
}

// Prune deletes snapshot files older than retentionDays and returns the count removed.
func (s *Store) Prune() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneLocked()
}

func (s *Store) pruneLocked() (int, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	cutoff := s.now().UTC().Add(-time.Duration(s.retentionDays) * 24 * time.Hour)
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		fullPath := filepath.Join(s.dir, entry.Name())
		snap, err := ReadFile(fullPath)
		if err != nil {
			continue // leave unrecognized files untouched
		}
		ts := snap.CreatedAt
		if ts.IsZero() {
			if fi, statErr := entry.Info(); statErr == nil {
				ts = fi.ModTime().UTC()
			}
		}
		if !ts.IsZero() && ts.Before(cutoff) {
			if err := os.Remove(fullPath); err == nil {
				removed++
			}
		}
	}
	return removed, nil
}

// List returns all valid snapshots sorted newest-first.
func (s *Store) List() ([]Summary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

func (s *Store) listLocked() ([]Summary, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []Summary{}, nil
		}
		return nil, err
	}

	summaries := make([]Summary, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		fullPath := filepath.Join(s.dir, entry.Name())
		snap, err := ReadFile(fullPath)
		if err != nil {
			continue
		}
		var size int64
		if fi, statErr := entry.Info(); statErr == nil {
			size = fi.Size()
		}
		online, stopped := 0, 0
		for _, a := range snap.Apps {
			if a.Status == DesiredStopped {
				stopped++
			} else {
				online++
			}
		}
		summaries = append(summaries, Summary{
			ID:           snap.ID,
			Path:         fullPath,
			CreatedAt:    snap.CreatedAt,
			Trigger:      snap.Trigger,
			Hash:         snap.Hash,
			ProcessCount: len(snap.Apps),
			OnlineCount:  online,
			StoppedCount: stopped,
			SizeBytes:    size,
		})
	}

	sort.Slice(summaries, func(i, j int) bool {
		if !summaries[i].CreatedAt.Equal(summaries[j].CreatedAt) {
			return summaries[i].CreatedAt.After(summaries[j].CreatedAt)
		}
		return summaries[i].ID > summaries[j].ID
	})
	return summaries, nil
}

// Load resolves a snapshot reference and returns the Snapshot and its file path.
// Supported references:
//   - "latest" (newest snapshot)
//   - "prev" or "latest~1" (second newest), or "latest~N"
//   - exact snapshot ID (with or without ".json")
//   - unique ID prefix (e.g. "2026-12-31T14-08")
//   - explicit file path on disk
func (s *Store) Load(ref string) (*Snapshot, string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, "", fmt.Errorf("snapshot ID is required")
	}

	// Direct file path if it exists on disk.
	if strings.ContainsRune(ref, os.PathSeparator) || strings.HasSuffix(ref, ".json") {
		if fi, err := os.Stat(ref); err == nil && !fi.IsDir() {
			snap, err := ReadFile(ref)
			if err != nil {
				return nil, "", err
			}
			return snap, ref, nil
		}
	}

	summaries, err := s.List()
	if err != nil {
		return nil, "", err
	}
	if len(summaries) == 0 {
		return nil, "", fmt.Errorf("no snapshots found in %s", s.dir)
	}

	// Symbolic references: latest, prev, latest~N.
	if ref == "latest" {
		snap, err := ReadFile(summaries[0].Path)
		return snap, summaries[0].Path, err
	}
	if ref == "prev" {
		if len(summaries) < 2 {
			return nil, "", fmt.Errorf("no previous snapshot (only 1 snapshot exists)")
		}
		snap, err := ReadFile(summaries[1].Path)
		return snap, summaries[1].Path, err
	}
	if strings.HasPrefix(ref, "latest~") {
		nStr := strings.TrimPrefix(ref, "latest~")
		n, err := strconv.Atoi(nStr)
		if err != nil || n < 0 {
			return nil, "", fmt.Errorf("invalid snapshot reference %q", ref)
		}
		if n >= len(summaries) {
			return nil, "", fmt.Errorf("snapshot %q out of range (only %d snapshots available)", ref, len(summaries))
		}
		snap, err := ReadFile(summaries[n].Path)
		return snap, summaries[n].Path, err
	}

	cleanRef := strings.TrimSuffix(ref, ".json")
	var matches []Summary
	for _, sum := range summaries {
		if sum.ID == cleanRef {
			snap, err := ReadFile(sum.Path)
			return snap, sum.Path, err
		}
		if strings.HasPrefix(sum.ID, cleanRef) {
			matches = append(matches, sum)
		}
	}
	if len(matches) == 1 {
		snap, err := ReadFile(matches[0].Path)
		return snap, matches[0].Path, err
	}
	if len(matches) > 1 {
		ids := make([]string, 0, len(matches))
		for _, m := range matches {
			ids = append(ids, m.ID)
		}
		return nil, "", fmt.Errorf("ambiguous snapshot prefix %q matches %d snapshots (%s)", ref, len(matches), strings.Join(ids, ", "))
	}
	return nil, "", fmt.Errorf("snapshot %q not found", ref)
}

// ReadFile parses and validates a snapshot JSON file from disk.
func ReadFile(path string) (*Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read snapshot %s: %w", path, err)
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("invalid snapshot JSON %s: %w", path, err)
	}
	if snap.Version != SchemaVersion {
		return nil, fmt.Errorf("unsupported snapshot version %d in %s", snap.Version, path)
	}
	if snap.ID == "" {
		snap.ID = strings.TrimSuffix(filepath.Base(path), ".json")
	}
	if snap.Apps == nil {
		snap.Apps = []AppEntry{}
	}
	for i, a := range snap.Apps {
		if a.Name == "" || a.Command == "" {
			return nil, fmt.Errorf("snapshot %s: app[%d] missing name or command", path, i)
		}
		if a.Status == "" {
			snap.Apps[i].Status = DesiredOnline
		}
	}
	return &snap, nil
}

func sanitizeTrigger(trigger string) string {
	trigger = strings.ToLower(strings.TrimSpace(trigger))
	if trigger == "" {
		return "change"
	}
	var b strings.Builder
	for _, r := range trigger {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else if r == '_' || r == ' ' {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "change"
	}
	return out
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".snap-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
