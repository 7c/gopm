package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func resolveJSON(t *testing.T, raw string) (*Resolved, []string, error) {
	t.Helper()
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return Resolve(&cfg, t.TempDir())
}

func TestResolve_TelemetryBothTelegrafAndVictoriaMetrics(t *testing.T) {
	r, _, err := resolveJSON(t, `{
		"telemetry": {
			"telegraf": {
				"udp": "127.0.0.1:8094",
				"measurement": "gopm_tg"
			},
			"victoriametrics": {
				"url": "https://vm.example.com",
				"username": "metrics",
				"password": "secret",
				"measurement": "gopm_vm"
			}
		}
	}`)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if !r.TelegrafEnabled || r.TelegrafAddr.String() != "127.0.0.1:8094" || r.TelegrafMeas != "gopm_tg" {
		t.Errorf("unexpected telegraf config: enabled=%v addr=%v meas=%q", r.TelegrafEnabled, r.TelegrafAddr, r.TelegrafMeas)
	}
	if !r.VMEnabled {
		t.Fatal("expected VMEnabled=true")
	}
	if r.VMURL != "https://vm.example.com/write" {
		t.Errorf("VMURL = %q, want https://vm.example.com/write", r.VMURL)
	}
	if r.VMUsername != "metrics" || r.VMPassword != "secret" || !r.VMHasAuth() {
		t.Errorf("unexpected VM auth: user=%q hasAuth=%v", r.VMUsername, r.VMHasAuth())
	}
	if r.VMMeas != "gopm_vm" {
		t.Errorf("VMMeas = %q, want gopm_vm", r.VMMeas)
	}
}

func TestResolve_VictoriaMetricsOnlyAndURLNormalization(t *testing.T) {
	cases := []struct {
		name    string
		rawURL  string
		wantURL string
	}{
		{"base url no slash", "http://127.0.0.1:8428", "http://127.0.0.1:8428/write"},
		{"base url trailing slash", "https://vm.example.com/", "https://vm.example.com/write"},
		{"explicit /write", "https://vm.example.com/write", "https://vm.example.com/write"},
		{"cluster insert path", "https://vm.example.com/insert/0/influx/write", "https://vm.example.com/insert/0/influx/write"},
		{"custom path with query", "https://vm.example.com/influx/write?db=prod", "https://vm.example.com/influx/write?db=prod"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _, err := resolveJSON(t, `{"telemetry":{"victoriametrics":{"url":"`+tc.rawURL+`"}}}`)
			if err != nil {
				t.Fatalf("Resolve(%q) error: %v", tc.rawURL, err)
			}
			if r.TelegrafEnabled {
				t.Errorf("expected TelegrafEnabled=false")
			}
			if !r.VMEnabled {
				t.Errorf("expected VMEnabled=true")
			}
			if r.VMURL != tc.wantURL {
				t.Errorf("VMURL = %q, want %q", r.VMURL, tc.wantURL)
			}
			if r.VMMeas != "gopm" {
				t.Errorf("default VMMeas = %q, want gopm", r.VMMeas)
			}
			if r.VMHasAuth() {
				t.Errorf("expected VMHasAuth=false without credentials")
			}
		})
	}
}

func TestResolve_VictoriaMetricsValidationAndRedaction(t *testing.T) {
	badConfigs := []string{
		`{"telemetry":{"victoriametrics":{}}}`,
		`{"telemetry":{"victoriametrics":{"url":""}}}`,
		`{"telemetry":{"victoriametrics":{"url":"ftp://vm.example.com/write"}}}`,
		`{"telemetry":{"victoriametrics":{"url":"vm.example.com:8428"}}}`,
		`{"telemetry":{"victoriametrics":{"url":"https:///write"}}}`,
	}
	for _, raw := range badConfigs {
		if _, _, err := resolveJSON(t, raw); err == nil {
			t.Errorf("expected validation error for %s", raw)
		}
	}

	// Null explicitly disables victoriametrics while keeping telegraf enabled.
	r, _, err := resolveJSON(t, `{"telemetry":{"telegraf":{"udp":"127.0.0.1:8094"},"victoriametrics":null}}`)
	if err != nil {
		t.Fatalf("unexpected error for null victoriametrics: %v", err)
	}
	if !r.TelegrafEnabled || r.VMEnabled {
		t.Errorf("got telegraf=%v vm=%v, want true/false", r.TelegrafEnabled, r.VMEnabled)
	}

	// Embedded URL credentials must be redacted by SafeVMURL.
	r, _, err = resolveJSON(t, `{"telemetry":{"victoriametrics":{"url":"https://alice:supersecret@vm.example.com/write"}}}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	safe := r.SafeVMURL()
	if strings.Contains(safe, "supersecret") {
		t.Errorf("SafeVMURL leaked password: %q", safe)
	}
	if !r.VMHasAuth() {
		t.Errorf("expected VMHasAuth=true when URL embeds userinfo")
	}
}

func TestResolvedRender_RedactsAndRoundTrips(t *testing.T) {
	home := t.TempDir()
	r, _, err := resolveJSON(t, `{
		"logs": {"max_size": "10M", "max_files": 5},
		"mcpserver": null,
		"telemetry": {
			"telegraf": {"udp": "127.0.0.1:8094"},
			"victoriametrics": {
				"url": "https://vm.example.com",
				"username": "metrics",
				"password": "topsecretpassword"
			}
		}
	}`)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	// Default render (showSecrets=false) must redact password.
	redactedJSON, err := json.MarshalIndent(r.Render(false), "", "  ")
	if err != nil {
		t.Fatalf("marshal redacted: %v", err)
	}
	if strings.Contains(string(redactedJSON), "topsecretpassword") {
		t.Errorf("Render(false) leaked password:\n%s", redactedJSON)
	}
	if !strings.Contains(string(redactedJSON), `"password": "[REDACTED]"`) {
		t.Errorf("Render(false) missing redacted marker:\n%s", redactedJSON)
	}
	if !strings.Contains(string(redactedJSON), `"mcpserver": null`) {
		t.Errorf("Render(false) should keep mcpserver: null:\n%s", redactedJSON)
	}
	if !strings.Contains(string(redactedJSON), `"url": "https://vm.example.com/write"`) {
		t.Errorf("Render(false) should normalize VM URL:\n%s", redactedJSON)
	}

	// Render(true) must round-trip back through Config + Resolve cleanly.
	fullJSON, err := json.MarshalIndent(r.Render(true), "", "  ")
	if err != nil {
		t.Fatalf("marshal full: %v", err)
	}
	var cfg2 Config
	if err := json.Unmarshal(fullJSON, &cfg2); err != nil {
		t.Fatalf("unmarshal rendered JSON: %v", err)
	}
	r2, _, err := Resolve(&cfg2, home)
	if err != nil {
		t.Fatalf("re-Resolve rendered JSON: %v", err)
	}
	if r2.LogMaxSize != r.LogMaxSize || r2.LogMaxFiles != r.LogMaxFiles {
		t.Errorf("logs mismatch after round-trip: %+v vs %+v", r2, r)
	}
	if r2.MCPEnabled != false || !r2.TelegrafEnabled || !r2.VMEnabled {
		t.Errorf("feature flags mismatch after round-trip: mcp=%v tg=%v vm=%v", r2.MCPEnabled, r2.TelegrafEnabled, r2.VMEnabled)
	}
	if r2.VMPassword != "topsecretpassword" || r2.VMURL != "https://vm.example.com/write" {
		t.Errorf("VM config mismatch after round-trip: url=%q pass=%q", r2.VMURL, r2.VMPassword)
	}
}

func TestResolve_MCPDisabledByDefault(t *testing.T) {
	home := t.TempDir()

	// No config file at all (cfg == nil) -> MCP disabled.
	r, _, err := Resolve(nil, home)
	if err != nil {
		t.Fatalf("Resolve(nil) failed: %v", err)
	}
	if r.MCPEnabled {
		t.Fatal("expected MCPEnabled=false when no config file exists")
	}

	// Config file omitting mcpserver -> MCP disabled.
	r, _, err = resolveJSON(t, `{"logs": {"max_files": 2}}`)
	if err != nil {
		t.Fatalf("Resolve({}) failed: %v", err)
	}
	if r.MCPEnabled {
		t.Fatal("expected MCPEnabled=false when mcpserver key is absent")
	}

	// Explicit null -> MCP disabled.
	r, _, err = resolveJSON(t, `{"mcpserver": null}`)
	if err != nil {
		t.Fatalf("Resolve(null) failed: %v", err)
	}
	if r.MCPEnabled {
		t.Fatal("expected MCPEnabled=false when mcpserver is null")
	}
}

func TestResolve_MCPTokenAndOriginsValidation(t *testing.T) {
	badConfigs := []string{
		`{"mcpserver": {}}`,
		`{"mcpserver": {"port": 18999, "uri": "/mcp"}}`,
		`{"mcpserver": {"token": ""}}`,
		`{"mcpserver": {"token": "   "}}`,
		`{"mcpserver": {"token": "tok", "allowed_origins": ["*"]}}`,
		`{"mcpserver": {"token": "tok", "allowed_origins": ["http://localhost:5173/path"]}}`,
		`{"mcpserver": {"token": "tok", "allowed_origins": ["ftp://localhost:5173"]}}`,
		`{"mcpserver": {"token": "tok", "allowed_origins": ["http://user:pass@localhost:5173"]}}`,
	}
	for _, raw := range badConfigs {
		if _, _, err := resolveJSON(t, raw); err == nil {
			t.Errorf("expected validation error for %s", raw)
		}
	}

	r, _, err := resolveJSON(t, `{
		"mcpserver": {
			"device": ["127.0.0.1"],
			"port": 9512,
			"uri": "/mcp",
			"token": "  super-secret-token  ",
			"allowed_origins": ["HTTP://LocalHost:5173/"]
		}
	}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !r.MCPEnabled {
		t.Fatal("expected MCPEnabled=true")
	}
	if r.MCPToken != "super-secret-token" {
		t.Errorf("MCPToken = %q, want trimmed token", r.MCPToken)
	}
	if len(r.MCPAllowedOrigins) != 1 || r.MCPAllowedOrigins[0] != "http://localhost:5173" {
		t.Errorf("MCPAllowedOrigins = %v, want [http://localhost:5173]", r.MCPAllowedOrigins)
	}

	// Render(false) must redact MCP token; Render(true) must preserve and round-trip.
	redacted, err := json.MarshalIndent(r.Render(false), "", "  ")
	if err != nil {
		t.Fatalf("marshal redacted: %v", err)
	}
	if strings.Contains(string(redacted), "super-secret-token") {
		t.Errorf("Render(false) leaked MCP token:\n%s", redacted)
	}
	if !strings.Contains(string(redacted), `"token": "[REDACTED]"`) {
		t.Errorf("Render(false) missing redacted MCP token:\n%s", redacted)
	}

	full, err := json.MarshalIndent(r.Render(true), "", "  ")
	if err != nil {
		t.Fatalf("marshal full: %v", err)
	}
	var cfg2 Config
	if err := json.Unmarshal(full, &cfg2); err != nil {
		t.Fatalf("unmarshal full: %v", err)
	}
	r2, _, err := Resolve(&cfg2, t.TempDir())
	if err != nil {
		t.Fatalf("re-Resolve failed: %v", err)
	}
	if !r2.MCPEnabled || r2.MCPToken != "super-secret-token" || len(r2.MCPAllowedOrigins) != 1 {
		t.Errorf("MCP round-trip mismatch: enabled=%v token=%q origins=%v", r2.MCPEnabled, r2.MCPToken, r2.MCPAllowedOrigins)
	}
}

func TestResolve_SnapshotsDefaultsDisableAndValidation(t *testing.T) {
	home := t.TempDir()

	// Default (no config file): enabled with 30-day retention under $GOPM_HOME/snapshots.
	r, _, err := Resolve(nil, home)
	if err != nil {
		t.Fatalf("Resolve(nil): %v", err)
	}
	if !r.SnapshotsEnabled || r.SnapshotsRetentionDays != 30 {
		t.Fatalf("expected default snapshots enabled (30d), got enabled=%v days=%d", r.SnapshotsEnabled, r.SnapshotsRetentionDays)
	}
	if !strings.HasSuffix(r.SnapshotsDir, "/snapshots") {
		t.Errorf("unexpected default SnapshotsDir: %q", r.SnapshotsDir)
	}

	// Explicit null disables snapshots and renders "snapshots": null.
	rNull, _, err := resolveJSON(t, `{"snapshots": null}`)
	if err != nil {
		t.Fatalf("Resolve(null): %v", err)
	}
	if rNull.SnapshotsEnabled {
		t.Fatal("expected SnapshotsEnabled=false for snapshots: null")
	}
	renderedNull, _ := json.MarshalIndent(rNull.Render(false), "", "  ")
	if !strings.Contains(string(renderedNull), `"snapshots": null`) {
		t.Errorf("Render should emit snapshots: null:\n%s", renderedNull)
	}

	// Custom retention_days and directory.
	rCustom, _, err := resolveJSON(t, `{"snapshots": {"directory": "/tmp/gopm-snaps", "retention_days": 14}}`)
	if err != nil {
		t.Fatalf("Resolve(custom): %v", err)
	}
	if !rCustom.SnapshotsEnabled || rCustom.SnapshotsDir != "/tmp/gopm-snaps" || rCustom.SnapshotsRetentionDays != 14 {
		t.Errorf("unexpected custom snapshots: enabled=%v dir=%q days=%d", rCustom.SnapshotsEnabled, rCustom.SnapshotsDir, rCustom.SnapshotsRetentionDays)
	}

	// Invalid retention_days (< 1) fails validation.
	for _, bad := range []string{`{"snapshots": {"retention_days": 0}}`, `{"snapshots": {"retention_days": -5}}`} {
		if _, _, err := resolveJSON(t, bad); err == nil {
			t.Errorf("expected validation error for %s", bad)
		}
	}
}
