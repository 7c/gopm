package test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestTelemetryDualTelegrafAndVictoriaMetrics boots a real gopm daemon with
// both Telegraf (local UDP listener) and VictoriaMetrics (local httptest
// server with Basic Auth) configured, starts a process, and verifies both
// backends receive metrics simultaneously while `gopm status` redacts the password.
func TestTelemetryDualTelegrafAndVictoriaMetrics(t *testing.T) {
	env := NewTestEnv(t)

	// Local UDP listener standing in for Telegraf.
	udpAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve udp: %v", err)
	}
	udpConn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer udpConn.Close()

	// Local HTTP server standing in for VictoriaMetrics.
	var (
		mu       sync.Mutex
		vmBodies []string
		vmUser   string
		vmPass   string
		vmPath   string
	)
	vmHit := make(chan struct{}, 10)
	vmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u, p, _ := r.BasicAuth()
		mu.Lock()
		vmBodies = append(vmBodies, string(body))
		vmUser, vmPass = u, p
		vmPath = r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		select {
		case vmHit <- struct{}{}:
		default:
		}
	}))
	defer vmSrv.Close()

	// Write gopm.config.json enabling BOTH telegraf and victoriametrics.
	cfg := map[string]interface{}{
		"mcpserver": nil,
		"telemetry": map[string]interface{}{
			"telegraf": map[string]interface{}{
				"udp":         udpConn.LocalAddr().String(),
				"measurement": "gopm",
			},
			"victoriametrics": map[string]interface{}{
				"url":         vmSrv.URL, // base URL -> normalized to /write
				"username":    "vmuser",
				"password":    "dummy-secret-password",
				"measurement": "gopm",
			},
		},
	}
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.Home, "gopm.config.json"), cfgBytes, 0644); err != nil {
		t.Fatal(err)
	}

	// Start daemon and a managed process.
	env.MustGopm("start", env.TestappBin, "--name", "dual-metrics-app", "--", "--run-forever")
	env.WaitForStatus("dual-metrics-app", "online", 5*time.Second)

	// Verify `gopm status` and `gopm status --json` never expose the password.
	statusOut := env.MustGopm("status")
	if strings.Contains(statusOut, "dummy-secret-password") {
		t.Errorf("gopm status leaked VictoriaMetrics password:\n%s", statusOut)
	}
	if !strings.Contains(statusOut, "VictoriaMetrics: enabled") {
		t.Errorf("gopm status missing VictoriaMetrics section:\n%s", statusOut)
	}
	statusJSON := env.MustGopm("status", "--json")
	if strings.Contains(statusJSON, "dummy-secret-password") {
		t.Errorf("gopm status --json leaked VictoriaMetrics password:\n%s", statusJSON)
	}

	// Receive at least one UDP packet containing our process.
	udpConn.SetReadDeadline(time.Now().Add(8 * time.Second))
	buf := make([]byte, 64*1024)
	var tgGot string
	for {
		n, _, err := udpConn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("timed out waiting for Telegraf UDP metrics: %v", err)
		}
		pkt := string(buf[:n])
		if strings.Contains(pkt, "name=dual-metrics-app") {
			tgGot = pkt
			break
		}
	}
	if !strings.Contains(tgGot, "gopm_daemon,host=") {
		t.Errorf("Telegraf packet missing gopm_daemon line:\n%s", tgGot)
	}

	// Wait for at least one VictoriaMetrics POST containing our process.
	deadline := time.After(8 * time.Second)
	var vmGot string
	for vmGot == "" {
		select {
		case <-vmHit:
			mu.Lock()
			for _, b := range vmBodies {
				if strings.Contains(b, "name=dual-metrics-app") {
					vmGot = b
					break
				}
			}
			mu.Unlock()
		case <-deadline:
			t.Fatalf("timed out waiting for VictoriaMetrics HTTP metrics")
		}
	}

	mu.Lock()
	gotUser, gotPass, gotPath := vmUser, vmPass, vmPath
	mu.Unlock()

	if gotPath != "/write" {
		t.Errorf("VictoriaMetrics request path = %q, want /write", gotPath)
	}
	if gotUser != "vmuser" || gotPass != "dummy-secret-password" {
		t.Errorf("VictoriaMetrics basic auth = (%q, %q), want (vmuser, dummy-secret-password)", gotUser, gotPass)
	}
	if !strings.Contains(vmGot, "gopm,host=") || !strings.Contains(vmGot, ",name=dual-metrics-app") {
		t.Errorf("VictoriaMetrics payload missing host-tagged process line:\n%s", vmGot)
	}
	if !strings.Contains(vmGot, "gopm_daemon,host=") {
		t.Errorf("VictoriaMetrics payload missing gopm_daemon line:\n%s", vmGot)
	}

	// Confirm daemon.log never logged the password.
	logBytes, err := os.ReadFile(filepath.Join(env.Home, "daemon.log"))
	if err == nil && strings.Contains(string(logBytes), "dummy-secret-password") {
		t.Errorf("daemon.log leaked VictoriaMetrics password!")
	}
}
