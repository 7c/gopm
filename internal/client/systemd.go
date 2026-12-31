package client

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const systemdUnitName = "gopm.service"

// Package-level hooks overridden in unit tests.
var (
	systemdUnitPath  = "/etc/systemd/system/" + systemdUnitName
	selfCgroupPath   = "/proc/self/cgroup"
	systemdUnitState = querySystemdUnitState
)

// systemdOwnership describes whether a GOPM_HOME is owned by an installed
// systemd unit when the calling CLI process is running outside that unit.
type systemdOwnership struct {
	managed bool
	state   string
}

// checkSystemdOwnership reports whether home is managed by /etc/systemd/system/gopm.service
// and the current CLI process is running outside gopm.service.
//
// Returns managed=false when:
//   - gopm.service is not installed (macOS, non-systemd Linux, dev environments)
//   - home does not match the unit's GOPM_HOME (e.g. tests or isolated homes)
//   - the current process is already running inside gopm.service (e.g. an older
//     Type=forking unit's ExecStart=/usr/local/bin/gopm resurrect)
func checkSystemdOwnership(home string) systemdOwnership {
	data, err := os.ReadFile(systemdUnitPath)
	if err != nil {
		return systemdOwnership{}
	}

	unitHome := parseSystemdUnitGopmHome(string(data))
	if unitHome == "" || filepath.Clean(unitHome) != filepath.Clean(home) {
		return systemdOwnership{}
	}

	if cgData, err := os.ReadFile(selfCgroupPath); err == nil {
		if isInsideSystemdUnit(string(cgData), systemdUnitName) {
			return systemdOwnership{}
		}
	}

	return systemdOwnership{
		managed: true,
		state:   systemdUnitState(systemdUnitName),
	}
}

// SystemdManagedHint returns a human-readable status message if home is owned
// by systemd gopm.service and the calling CLI is running outside that unit, or
// "" otherwise. Used by bare `gopm` so it prints a concise status line during
// restarts/suspend instead of dumping the full help screen.
func SystemdManagedHint(home string) string {
	own := checkSystemdOwnership(home)
	if !own.managed {
		return ""
	}
	return formatSystemdNotRunningError(own.state).Error()
}

func formatSystemdNotRunningError(state string) error {
	switch state {
	case "deactivating":
		return fmt.Errorf("gopm daemon is stopping (systemd %s is deactivating); retry in a moment", systemdUnitName)
	case "activating":
		return fmt.Errorf("gopm daemon is starting (systemd %s is activating); retry in a moment", systemdUnitName)
	case "active":
		return fmt.Errorf("gopm daemon is starting up (systemd %s is active); retry in a moment (or check: systemctl status gopm)", systemdUnitName)
	case "":
		return fmt.Errorf("gopm daemon is not running (managed by systemd %s); start it with: sudo systemctl start gopm (or gopm unsuspend)", systemdUnitName)
	default:
		return fmt.Errorf("gopm daemon is not running (managed by systemd %s, state: %s); start it with: sudo systemctl start gopm (or gopm unsuspend)", systemdUnitName, state)
	}
}

// parseSystemdUnitGopmHome extracts the GOPM_HOME path from a systemd unit
// file's Environment= directives, falling back to <HOME>/.gopm.
func parseSystemdUnitGopmHome(content string) string {
	var gopmHome, home string
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if !strings.HasPrefix(line, "Environment=") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, "Environment="))
		for _, tok := range splitEnvAssignments(rest) {
			k, v, ok := strings.Cut(tok, "=")
			if !ok {
				continue
			}
			switch k {
			case "GOPM_HOME":
				gopmHome = v
			case "HOME":
				home = v
			}
		}
	}
	if gopmHome != "" {
		return filepath.Clean(gopmHome)
	}
	if home != "" {
		return filepath.Clean(filepath.Join(home, ".gopm"))
	}
	return ""
}

// splitEnvAssignments splits systemd Environment= values, supporting optional
// double-quoted tokens (e.g. `GOPM_HOME="/root/.gopm"` or `"GOPM_HOME=/root/.gopm"`).
func splitEnvAssignments(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '"':
			inQuote = !inQuote
		case (ch == ' ' || ch == '\t') && !inQuote:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// isInsideSystemdUnit checks /proc/self/cgroup content to see whether the
// current process belongs to the given systemd unit (v1 or v2 cgroups).
func isInsideSystemdUnit(cgroupContent string, unitName string) bool {
	suffix := "/" + unitName
	segment := "/" + unitName + "/"
	for _, rawLine := range strings.Split(cgroupContent, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		// Format: hierarchy-ID:controller-list:cgroup-path
		first := strings.IndexByte(line, ':')
		if first < 0 {
			continue
		}
		rest := line[first+1:]
		second := strings.IndexByte(rest, ':')
		if second < 0 {
			continue
		}
		cgPath := rest[second+1:]
		if strings.HasSuffix(cgPath, suffix) || strings.Contains(cgPath, segment) {
			return true
		}
	}
	return false
}

func querySystemdUnitState(unit string) string {
	out, _ := exec.Command("systemctl", "is-active", unit).Output()
	return strings.TrimSpace(string(out))
}
