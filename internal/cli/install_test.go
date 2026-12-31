package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnitTemplate(t *testing.T) {
	var buf bytes.Buffer
	if err := unitTemplate.Execute(&buf, unitData{User: "deploy", Home: "/home/deploy"}); err != nil {
		t.Fatalf("execute unitTemplate: %v", err)
	}
	out := buf.String()

	for _, want := range []string{
		"Type=simple",
		"User=deploy",
		"Environment=HOME=/home/deploy",
		"Environment=GOPM_HOME=/home/deploy/.gopm",
		"ExecStart=/usr/local/bin/gopm --daemon",
		"KillMode=mixed",
		"Restart=always",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("unit missing %q:\n%s", want, out)
		}
	}
	for _, forbid := range []string{"Type=forking", "PIDFile=", "ExecStop="} {
		if strings.Contains(out, forbid) {
			t.Errorf("unit should not contain %q:\n%s", forbid, out)
		}
	}
}

func TestInstallAndRemoveNeedrestartOverride(t *testing.T) {
	tmp := t.TempDir()
	missingDir := filepath.Join(tmp, "missing")
	confPath := filepath.Join(missingDir, "50-gopm.conf")

	// When needrestart conf.d does not exist, skip cleanly.
	written, err := installNeedrestartOverride(missingDir, confPath)
	if err != nil || written {
		t.Fatalf("missing dir: got written=%v err=%v, want false, nil", written, err)
	}

	// When conf.d exists, write override_rc rule.
	confDir := filepath.Join(tmp, "conf.d")
	if err := os.MkdirAll(confDir, 0755); err != nil {
		t.Fatal(err)
	}
	confPath = filepath.Join(confDir, "50-gopm.conf")
	written, err = installNeedrestartOverride(confDir, confPath)
	if err != nil || !written {
		t.Fatalf("existing dir: got written=%v err=%v, want true, nil", written, err)
	}

	data, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `$nrconf{override_rc}{qr(^gopm\.service$)} = 0;`) {
		t.Errorf("unexpected needrestart config:\n%s", string(data))
	}

	// Removal deletes the file and is idempotent.
	if err := removeNeedrestartOverride(confPath); err != nil {
		t.Fatalf("removeNeedrestartOverride: %v", err)
	}
	if _, err := os.Stat(confPath); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed", confPath)
	}
	if err := removeNeedrestartOverride(confPath); err != nil {
		t.Fatalf("second removeNeedrestartOverride should succeed: %v", err)
	}
}
