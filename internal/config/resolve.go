package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/7c/gopm/internal/protocol"
)

// BindAddr represents a resolved network address for binding.
type BindAddr struct {
	Addr  string // e.g. "100.64.0.5:18999"
	Label string // e.g. "tailscale0"
}

// Resolved holds the fully resolved, validated runtime configuration.
type Resolved struct {
	LogDir      string
	LogMaxSize  int64
	LogMaxFiles int

	MCPEnabled        bool
	MCPBindAddrs      []BindAddr
	MCPDevices        []string
	MCPPort           int
	MCPURI            string
	MCPToken          string
	MCPAllowedOrigins []string

	TelegrafEnabled bool
	TelegrafAddr    *net.UDPAddr
	TelegrafMeas    string

	VMEnabled  bool
	VMURL      string
	VMUsername string
	VMPassword string
	VMMeas     string

	SnapshotsEnabled       bool
	SnapshotsDir           string
	SnapshotsRetentionDays int
}

// SafeVMURL returns VMURL with any embedded URL password redacted so it is safe
// to display in logs and `gopm status`.
func (r *Resolved) SafeVMURL() string {
	if r == nil || r.VMURL == "" {
		return ""
	}
	u, err := url.Parse(r.VMURL)
	if err != nil {
		return r.VMURL
	}
	return u.Redacted()
}

// VMHasAuth reports whether HTTP basic authentication is configured for VictoriaMetrics.
func (r *Resolved) VMHasAuth() bool {
	if r == nil {
		return false
	}
	if r.VMUsername != "" || r.VMPassword != "" {
		return true
	}
	if u, err := url.Parse(r.VMURL); err == nil && u.User != nil {
		return true
	}
	return false
}

// Resolve takes a raw Config (may be nil) and returns the validated runtime config.
func Resolve(cfg *Config, gopmHome string) (*Resolved, []string, error) {
	r := &Resolved{}
	var warnings []string

	// --- Logs (cannot be disabled, null = defaults + warning) ---
	logDefaults := LogsConfig{
		Directory: filepath.Join(gopmHome, "logs"),
		MaxSize:   "100M",
		MaxFiles:  3,
	}

	if cfg == nil || cfg.Logs == nil {
		r.LogDir = logDefaults.Directory
		r.LogMaxSize = 104857600
		r.LogMaxFiles = 3
	} else if isJSONNull(cfg.Logs) {
		warnings = append(warnings, "logs: null treated as defaults (logging cannot be disabled)")
		r.LogDir = logDefaults.Directory
		r.LogMaxSize = 104857600
		r.LogMaxFiles = 3
	} else {
		logs := logDefaults
		if err := json.Unmarshal(cfg.Logs, &logs); err != nil {
			return nil, nil, fmt.Errorf("logs: %w", err)
		}
		// Resolve ~ in directory. Fail loudly if home is unresolvable rather
		// than leaving a literal "~" that gets created as a directory named "~".
		if logs.Directory == "~" || strings.HasPrefix(logs.Directory, "~/") {
			home := protocol.UserHome()
			if home == "" {
				return nil, nil, fmt.Errorf("logs.directory %q uses ~ but home directory cannot be determined ($HOME unset); set an absolute path or GOPM_HOME", logs.Directory)
			}
			logs.Directory = filepath.Join(home, strings.TrimPrefix(logs.Directory[1:], "/"))
		}
		// Validate max_size
		maxSize, err := protocol.ParseSize(logs.MaxSize)
		if err != nil {
			return nil, nil, fmt.Errorf("logs.max_size %q - expected format like \"1M\", \"500K\", \"10M\"", logs.MaxSize)
		}
		// Validate max_files
		if logs.MaxFiles < 0 {
			return nil, nil, fmt.Errorf("logs.max_files must be >= 0 (got: %d)", logs.MaxFiles)
		}
		r.LogDir = logs.Directory
		r.LogMaxSize = maxSize
		r.LogMaxFiles = logs.MaxFiles
	}

	// --- MCP Server (absent/null = disabled; object = enabled, token required) ---
	if cfg == nil || cfg.MCPServer == nil || isJSONNull(cfg.MCPServer) {
		r.MCPEnabled = false
	} else {
		mcp := MCPServerConfig{Port: 18999, URI: "/mcp"}
		if err := json.Unmarshal(cfg.MCPServer, &mcp); err != nil {
			return nil, nil, fmt.Errorf("mcpserver: %w", err)
		}
		// Validate port
		if mcp.Port < 1 || mcp.Port > 65535 {
			return nil, nil, fmt.Errorf("mcpserver.port must be 1-65535 (got: %d)", mcp.Port)
		}
		// Validate URI
		if mcp.URI == "" {
			mcp.URI = "/mcp"
		}
		if !strings.HasPrefix(mcp.URI, "/") {
			return nil, nil, fmt.Errorf("mcpserver.uri must start with \"/\" (got: %q)", mcp.URI)
		}
		// Validate bearer token (required whenever MCP HTTP server is enabled)
		mcp.Token = strings.TrimSpace(mcp.Token)
		if mcp.Token == "" {
			return nil, nil, fmt.Errorf("mcpserver.token is required when mcpserver is enabled (set a bearer token or set \"mcpserver\": null to disable)")
		}
		// Validate optional allowed_origins
		var origins []string
		for _, rawOrigin := range mcp.AllowedOrigins {
			norm, err := normalizeOrigin(rawOrigin)
			if err != nil {
				return nil, nil, err
			}
			origins = append(origins, norm)
		}
		// Resolve devices
		addrs, devWarnings := resolveDevices(mcp.Device, mcp.Port)
		warnings = append(warnings, devWarnings...)
		devices := mcp.Device
		if len(devices) == 0 {
			devices = []string{"127.0.0.1"}
		}
		r.MCPEnabled = true
		r.MCPBindAddrs = addrs
		r.MCPDevices = devices
		r.MCPPort = mcp.Port
		r.MCPURI = mcp.URI
		r.MCPToken = mcp.Token
		r.MCPAllowedOrigins = origins
	}

	// --- Telemetry (absent/null = disabled) ---
	if cfg == nil || cfg.Telemetry == nil || isJSONNull(cfg.Telemetry) {
		r.TelegrafEnabled = false
		r.VMEnabled = false
	} else {
		var tel TelemetryConfig
		if err := json.Unmarshal(cfg.Telemetry, &tel); err != nil {
			return nil, nil, fmt.Errorf("telemetry: %w", err)
		}
		if tel.Telegraf != nil {
			if tel.Telegraf.UDP == "" {
				return nil, nil, fmt.Errorf("telemetry.telegraf.udp is required when telegraf is enabled")
			}
			addr, err := net.ResolveUDPAddr("udp", tel.Telegraf.UDP)
			if err != nil {
				return nil, nil, fmt.Errorf("telemetry.telegraf.udp %q - expected \"host:port\"", tel.Telegraf.UDP)
			}
			meas := tel.Telegraf.Measurement
			if meas == "" {
				meas = "gopm"
			}
			r.TelegrafEnabled = true
			r.TelegrafAddr = addr
			r.TelegrafMeas = meas
		}
		if tel.VictoriaMetrics != nil {
			vmURL, err := normalizeVMURL(tel.VictoriaMetrics.URL)
			if err != nil {
				return nil, nil, err
			}
			meas := tel.VictoriaMetrics.Measurement
			if meas == "" {
				meas = "gopm"
			}
			r.VMEnabled = true
			r.VMURL = vmURL
			r.VMUsername = tel.VictoriaMetrics.Username
			r.VMPassword = tel.VictoriaMetrics.Password
			r.VMMeas = meas
		}
	}

	// --- Snapshots (absent = enabled with 30d retention, null = disabled) ---
	snapDefaults := SnapshotsConfig{
		Directory:     filepath.Join(gopmHome, "snapshots"),
		RetentionDays: 30,
	}
	if cfg == nil || cfg.Snapshots == nil {
		r.SnapshotsEnabled = true
		r.SnapshotsDir = snapDefaults.Directory
		r.SnapshotsRetentionDays = snapDefaults.RetentionDays
	} else if isJSONNull(cfg.Snapshots) {
		r.SnapshotsEnabled = false
	} else {
		snaps := snapDefaults
		if err := json.Unmarshal(cfg.Snapshots, &snaps); err != nil {
			return nil, nil, fmt.Errorf("snapshots: %w", err)
		}
		if snaps.Directory == "" {
			snaps.Directory = snapDefaults.Directory
		}
		if snaps.Directory == "~" || strings.HasPrefix(snaps.Directory, "~/") {
			home := protocol.UserHome()
			if home == "" {
				return nil, nil, fmt.Errorf("snapshots.directory %q uses ~ but home directory cannot be determined ($HOME unset); set an absolute path or GOPM_HOME", snaps.Directory)
			}
			snaps.Directory = filepath.Join(home, strings.TrimPrefix(snaps.Directory[1:], "/"))
		}
		if snaps.RetentionDays < 1 {
			return nil, nil, fmt.Errorf("snapshots.retention_days must be >= 1 (got: %d)", snaps.RetentionDays)
		}
		r.SnapshotsEnabled = true
		r.SnapshotsDir = snaps.Directory
		r.SnapshotsRetentionDays = snaps.RetentionDays
	}

	return r, warnings, nil
}

// normalizeOrigin validates and normalizes an HTTP(S) Origin entry
// (e.g. "http://localhost:5173"). Wildcards, credentials, paths, queries, and
// fragments are rejected.
func normalizeOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "*" {
		return "", fmt.Errorf("mcpserver.allowed_origins %q - must be an explicit http(s) origin without wildcards", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("mcpserver.allowed_origins %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("mcpserver.allowed_origins %q - scheme must be http or https", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("mcpserver.allowed_origins %q - missing host", raw)
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("mcpserver.allowed_origins %q - must contain only scheme, host, and optional port", raw)
	}
	return scheme + "://" + strings.ToLower(u.Host), nil
}

// resolveDevices resolves device names to bind addresses with warnings.
func resolveDevices(devices []string, port int) ([]BindAddr, []string) {
	if len(devices) == 0 {
		return []BindAddr{{Addr: fmt.Sprintf("127.0.0.1:%d", port), Label: "loopback"}}, nil
	}
	var addrs []BindAddr
	var warnings []string
	for _, dev := range devices {
		ip := resolveDevice(dev)
		if ip == "" {
			warnings = append(warnings, fmt.Sprintf("mcpserver.device %q - interface not found (skipped)", dev))
			continue
		}
		addrs = append(addrs, BindAddr{
			Addr:  fmt.Sprintf("%s:%d", ip, port),
			Label: dev,
		})
	}
	if len(addrs) == 0 {
		addrs = []BindAddr{{Addr: fmt.Sprintf("127.0.0.1:%d", port), Label: "loopback"}}
	}
	return addrs, warnings
}

// resolveDevice resolves a device name/IP/hostname to an IP string.
func resolveDevice(dev string) string {
	if ip := net.ParseIP(dev); ip != nil {
		return ip.String()
	}
	if dev == "localhost" {
		return "127.0.0.1"
	}
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
			return ipNet.IP.String()
		}
	}
	return ""
}

// normalizeVMURL validates a VictoriaMetrics endpoint URL. If the URL has no
// path (or only "/"), "/write" is appended so users can supply either a base
// URL (e.g. "https://vm.example.com") or a full write path (e.g.
// "https://vm.example.com/write" or "https://vminsert:8480/insert/0/influx/write").
func normalizeVMURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("telemetry.victoriametrics.url is required when victoriametrics is enabled")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("telemetry.victoriametrics.url %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("telemetry.victoriametrics.url %q - scheme must be http or https", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("telemetry.victoriametrics.url %q - missing host", raw)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/write"
	}
	return u.String(), nil
}

// RenderedConfig is the JSON-serializable representation of a fully resolved
// gopm.config.json (with defaults filled in, ~ expanded, and VM URL normalized).
type RenderedConfig struct {
	Logs      LogsConfig        `json:"logs"`
	MCPServer *MCPServerConfig  `json:"mcpserver"`
	Telemetry RenderedTelemetry `json:"telemetry"`
	Snapshots *SnapshotsConfig  `json:"snapshots"`
}

// RenderedTelemetry always emits both keys explicitly (null when disabled) so
// operators can see every supported telemetry backend in `gopm config print`.
type RenderedTelemetry struct {
	Telegraf        *TelegrafConfig        `json:"telegraf"`
	VictoriaMetrics *VictoriaMetricsConfig `json:"victoriametrics"`
}

// Render converts a Resolved runtime config back into a valid gopm.config.json
// structure. Unless showSecrets is true, passwords and embedded URL credentials
// are redacted.
func (r *Resolved) Render(showSecrets bool) RenderedConfig {
	out := RenderedConfig{
		Logs: LogsConfig{
			Directory: r.LogDir,
			MaxSize:   protocol.FormatSize(r.LogMaxSize),
			MaxFiles:  r.LogMaxFiles,
		},
	}

	if r.MCPEnabled {
		devs := make([]string, len(r.MCPDevices))
		copy(devs, r.MCPDevices)
		tok := r.MCPToken
		if !showSecrets && tok != "" {
			tok = "[REDACTED]"
		}
		var origins []string
		if len(r.MCPAllowedOrigins) > 0 {
			origins = make([]string, len(r.MCPAllowedOrigins))
			copy(origins, r.MCPAllowedOrigins)
		}
		out.MCPServer = &MCPServerConfig{
			Device:         devs,
			Port:           r.MCPPort,
			URI:            r.MCPURI,
			Token:          tok,
			AllowedOrigins: origins,
		}
	}

	if r.TelegrafEnabled && r.TelegrafAddr != nil {
		out.Telemetry.Telegraf = &TelegrafConfig{
			UDP:         r.TelegrafAddr.String(),
			Measurement: r.TelegrafMeas,
		}
	}

	if r.VMEnabled && r.VMURL != "" {
		vmURL := r.SafeVMURL()
		pass := r.VMPassword
		if showSecrets {
			vmURL = r.VMURL
		} else if pass != "" {
			pass = "[REDACTED]"
		}
		out.Telemetry.VictoriaMetrics = &VictoriaMetricsConfig{
			URL:         vmURL,
			Username:    r.VMUsername,
			Password:    pass,
			Measurement: r.VMMeas,
		}
	}

	if r.SnapshotsEnabled {
		out.Snapshots = &SnapshotsConfig{
			Directory:     r.SnapshotsDir,
			RetentionDays: r.SnapshotsRetentionDays,
		}
	}

	return out
}
