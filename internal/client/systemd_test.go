package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSystemdUnitGopmHome(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name: "explicit GOPM_HOME",
			content: `[Service]
User=root
Environment=HOME=/root
Environment=GOPM_HOME=/root/.gopm
`,
			want: "/root/.gopm",
		},
		{
			name: "quoted and multi-assignment",
			content: `[Service]
Environment="HOME=/home/deploy" "GOPM_HOME=/var/lib/gopm/"
`,
			want: "/var/lib/gopm",
		},
		{
			name: "fallback to HOME",
			content: `[Service]
Environment=HOME=/home/deploy
`,
			want: "/home/deploy/.gopm",
		},
		{
			name: "no environment",
			content: `[Service]
ExecStart=/usr/local/bin/gopm --daemon
`,
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseSystemdUnitGopmHome(tc.content); got != tc.want {
				t.Errorf("parseSystemdUnitGopmHome() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsInsideSystemdUnit(t *testing.T) {
	cases := []struct {
		name   string
		cgroup string
		want   bool
	}{
		{
			name:   "cgroup v2 inside gopm.service",
			cgroup: "0::/system.slice/gopm.service\n",
			want:   true,
		},
		{
			name:   "cgroup v1 inside gopm.service",
			cgroup: "1:name=systemd:/system.slice/gopm.service\n0::/system.slice/gopm.service\n",
			want:   true,
		},
		{
			name:   "ssh user session",
			cgroup: "0::/user.slice/user-0.slice/session-42.scope\n",
			want:   false,
		},
		{
			name:   "different service with similar prefix",
			cgroup: "0::/system.slice/gopm.service.d\n",
			want:   false,
		},
		{
			name:   "child sub-cgroup inside gopm.service",
			cgroup: "0::/system.slice/gopm.service/worker\n",
			want:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isInsideSystemdUnit(tc.cgroup, "gopm.service"); got != tc.want {
				t.Errorf("isInsideSystemdUnit() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCheckSystemdOwnership(t *testing.T) {
	tmp := t.TempDir()
	unitFile := filepath.Join(tmp, "gopm.service")
	cgFile := filepath.Join(tmp, "cgroup")

	origUnit := systemdUnitPath
	origCg := selfCgroupPath
	origState := systemdUnitState
	t.Cleanup(func() {
		systemdUnitPath = origUnit
		selfCgroupPath = origCg
		systemdUnitState = origState
	})

	systemdUnitPath = unitFile
	selfCgroupPath = cgFile
	systemdUnitState = func(string) string { return "deactivating" }

	// 1. No unit file -> not managed.
	if own := checkSystemdOwnership("/root/.gopm"); own.managed {
		t.Fatalf("expected managed=false when unit file absent")
	}

	// Write unit file for /root/.gopm.
	unitContent := "[Service]\nEnvironment=HOME=/root\nEnvironment=GOPM_HOME=/root/.gopm\n"
	if err := os.WriteFile(unitFile, []byte(unitContent), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cgFile, []byte("0::/user.slice/user-0.slice/session-1.scope\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 2. Different GOPM_HOME (e.g. test temp dir) -> not managed.
	if own := checkSystemdOwnership("/tmp/gp-test-123"); own.managed {
		t.Fatalf("expected managed=false for non-matching GOPM_HOME")
	}

	// 3. Matching GOPM_HOME from SSH session -> managed!
	own := checkSystemdOwnership("/root/.gopm")
	if !own.managed || own.state != "deactivating" {
		t.Fatalf("got %+v, want managed=true state=deactivating", own)
	}
	errMsg := formatSystemdNotRunningError(own.state).Error()
	if !strings.Contains(errMsg, "deactivating") {
		t.Errorf("expected deactivating in error message, got: %q", errMsg)
	}
	if hint := SystemdManagedHint("/root/.gopm"); !strings.Contains(hint, "deactivating") {
		t.Errorf("SystemdManagedHint() = %q, want deactivating hint", hint)
	}

	// 4. Matching GOPM_HOME from INSIDE gopm.service -> allowed to auto-start.
	if err := os.WriteFile(cgFile, []byte("0::/system.slice/gopm.service\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if own := checkSystemdOwnership("/root/.gopm"); own.managed {
		t.Fatalf("expected managed=false when running inside gopm.service")
	}
	if hint := SystemdManagedHint("/root/.gopm"); hint != "" {
		t.Errorf("SystemdManagedHint() inside unit = %q, want empty", hint)
	}
}
