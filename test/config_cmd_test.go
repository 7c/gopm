package test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigCommand_PrintSampleValidate(t *testing.T) {
	env := NewTestEnv(t)

	// 1. Default `gopm config print` with no config file prints valid rendered JSON.
	out := env.MustGopm("config", "print")
	var rendered map[string]interface{}
	if err := json.Unmarshal([]byte(out), &rendered); err != nil {
		t.Fatalf("gopm config print not valid JSON: %v\n%s", err, out)
	}
	if _, ok := rendered["logs"]; !ok {
		t.Errorf("rendered config missing logs:\n%s", out)
	}
	if v, ok := rendered["mcpserver"]; !ok {
		t.Errorf("rendered config missing mcpserver:\n%s", out)
	} else if v != nil {
		t.Errorf("default mcpserver should be null (disabled), got %v:\n%s", v, out)
	}
	if _, ok := rendered["telemetry"]; !ok {
		t.Errorf("rendered config missing telemetry:\n%s", out)
	}

	// 2. Write a config with MCP token + VictoriaMetrics password and verify redaction vs --show-secrets.
	cfgPath := filepath.Join(env.Home, "gopm.config.json")
	raw := `{
		"logs": {"max_size": "50M", "max_files": 4},
		"mcpserver": {
			"device": ["127.0.0.1"],
			"port": 18999,
			"uri": "/mcp",
			"token": "my-mcp-secret"
		},
		"telemetry": {
			"victoriametrics": {
				"url": "https://vm.example.com",
				"username": "vmuser",
				"password": "my-secret-value"
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}

	printed := env.MustGopm("config", "print")
	if strings.Contains(printed, "my-secret-value") || strings.Contains(printed, "my-mcp-secret") {
		t.Errorf("gopm config print leaked secret:\n%s", printed)
	}
	if !strings.Contains(printed, `"password": "[REDACTED]"`) {
		t.Errorf("gopm config print missing [REDACTED] password:\n%s", printed)
	}
	if !strings.Contains(printed, `"token": "[REDACTED]"`) {
		t.Errorf("gopm config print missing [REDACTED] token:\n%s", printed)
	}
	if !strings.Contains(printed, `"url": "https://vm.example.com/write"`) {
		t.Errorf("gopm config print did not render normalized VM URL:\n%s", printed)
	}
	if !strings.Contains(printed, `"max_size": "50M"`) {
		t.Errorf("gopm config print missing logs.max_size 50M:\n%s", printed)
	}

	// Bare `gopm config` matches `gopm config print`.
	bare := env.MustGopm("config")
	if bare != printed {
		t.Errorf("bare `gopm config` differed from `gopm config print`")
	}

	// `--show-secrets` includes both secrets.
	unredacted := env.MustGopm("config", "print", "--show-secrets")
	if !strings.Contains(unredacted, `"password": "my-secret-value"`) {
		t.Errorf("gopm config print --show-secrets missing password:\n%s", unredacted)
	}
	if !strings.Contains(unredacted, `"token": "my-mcp-secret"`) {
		t.Errorf("gopm config print --show-secrets missing token:\n%s", unredacted)
	}

	// 3. `gopm config sample` prints valid JSON with both telegraf and victoriametrics.
	sample := env.MustGopm("config", "sample")
	var sampleObj map[string]interface{}
	if err := json.Unmarshal([]byte(sample), &sampleObj); err != nil {
		t.Fatalf("gopm config sample not valid JSON: %v\n%s", err, sample)
	}
	if !strings.Contains(sample, `"victoriametrics"`) || !strings.Contains(sample, `"telegraf"`) {
		t.Errorf("gopm config sample missing telemetry backends:\n%s", sample)
	}

	// 4. `gopm config validate` passes for valid config and fails for invalid config.
	valOut := env.MustGopm("config", "validate")
	if !strings.Contains(valOut, "Configuration valid") {
		t.Errorf("unexpected validate output: %q", valOut)
	}
	badPath := filepath.Join(env.Home, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"telemetry":{"victoriametrics":{"url":"bad"}}}`), 0644); err != nil {
		t.Fatal(err)
	}
	_, _, code := env.Gopm("--config", badPath, "config", "validate")
	if code == 0 {
		t.Errorf("expected non-zero exit code for invalid config")
	}

	// MCP enabled without token must also fail validation.
	noTokPath := filepath.Join(env.Home, "notok.json")
	if err := os.WriteFile(noTokPath, []byte(`{"mcpserver":{"port":18999}}`), 0644); err != nil {
		t.Fatal(err)
	}
	_, _, code = env.Gopm("--config", noTokPath, "config", "validate")
	if code == 0 {
		t.Errorf("expected non-zero exit code for mcpserver without token")
	}

	// 5. `gopm export --help` focuses on process export (hides deprecated --new).
	exportHelp := env.MustGopm("export", "--help")
	if strings.Contains(exportHelp, "--new") {
		t.Errorf("gopm export --help should hide deprecated --new flag:\n%s", exportHelp)
	}
}
