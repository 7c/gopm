package telemetry

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/7c/gopm/internal/protocol"
)

const (
	vmHTTPTimeout     = 5 * time.Second
	vmQueueSize       = 2
	vmErrLogInterval  = 60 * time.Second
	vmMaxErrBodyBytes = 256
)

// VictoriaMetricsEmitter sends process and daemon metrics to VictoriaMetrics
// over HTTP POST using InfluxDB line protocol (default endpoint /write).
//
// Emit is strictly non-blocking: payloads are handed off to a single worker
// goroutine over a small buffered channel and dropped if the worker is busy,
// so a slow or unreachable VictoriaMetrics server can never stall metric
// sampling or process supervision.
type VictoriaMetricsEmitter struct {
	endpoint    string
	safeURL     string
	username    string
	password    string
	measurement string
	hostname    string
	client      *http.Client

	ch        chan string
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	wg        sync.WaitGroup

	lastErrLog time.Time
	inError    bool
}

// NewVictoriaMetricsEmitter creates and starts a non-blocking HTTP emitter for
// VictoriaMetrics. username and password are optional HTTP Basic Auth
// credentials; measurement defaults to "gopm" when empty.
func NewVictoriaMetricsEmitter(endpoint, username, password, measurement string) (*VictoriaMetricsEmitter, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, fmt.Errorf("victoriametrics: endpoint URL is required")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("victoriametrics: invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("victoriametrics: URL must be http(s) with a host")
	}
	if measurement == "" {
		measurement = "gopm"
	}
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "unknown"
	}

	ctx, cancel := context.WithCancel(context.Background())
	e := &VictoriaMetricsEmitter{
		endpoint:    endpoint,
		safeURL:     u.Redacted(),
		username:    username,
		password:    password,
		measurement: measurement,
		hostname:    hostname,
		client: &http.Client{
			Timeout: vmHTTPTimeout,
		},
		ch:     make(chan string, vmQueueSize),
		ctx:    ctx,
		cancel: cancel,
	}

	e.wg.Add(1)
	go e.worker()
	return e, nil
}

// Emit formats metrics in InfluxDB line protocol and enqueues them for async
// HTTP delivery. If the queue is full (e.g. VictoriaMetrics is unreachable),
// the sample is dropped without blocking.
func (e *VictoriaMetricsEmitter) Emit(procs []protocol.ProcessInfo, daemonUptime time.Duration, dc DaemonCounters) {
	if e == nil {
		return
	}
	payload := formatInfluxPayload(procs, daemonUptime, dc, e.measurement, e.hostname, true, time.Now().UnixNano())
	select {
	case e.ch <- payload:
	default:
		// Queue full — drop sample rather than blocking sampleMetrics().
	}
}

// SendSync formats and synchronously POSTs a single batch of metrics, returning
// any transport or HTTP error. Useful for tests and diagnostics.
func (e *VictoriaMetricsEmitter) SendSync(ctx context.Context, procs []protocol.ProcessInfo, daemonUptime time.Duration, dc DaemonCounters) error {
	if e == nil {
		return nil
	}
	payload := formatInfluxPayload(procs, daemonUptime, dc, e.measurement, e.hostname, true, time.Now().UnixNano())
	return e.sendPayload(ctx, payload)
}

func (e *VictoriaMetricsEmitter) worker() {
	defer e.wg.Done()
	for {
		select {
		case <-e.ctx.Done():
			return
		case payload := <-e.ch:
			if err := e.sendPayload(e.ctx, payload); err != nil {
				if e.ctx.Err() != nil {
					return
				}
				now := time.Now()
				if !e.inError || now.Sub(e.lastErrLog) >= vmErrLogInterval {
					slog.Warn("victoriametrics push failed", "url", e.safeURL, "error", err)
					e.lastErrLog = now
					e.inError = true
				}
			} else if e.inError {
				slog.Info("victoriametrics push recovered", "url", e.safeURL)
				e.inError = false
			}
		}
	}
}

func (e *VictoriaMetricsEmitter) sendPayload(ctx context.Context, payload string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, strings.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if e.username != "" || e.password != "" {
		req.SetBasicAuth(e.username, e.password)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, vmMaxErrBodyBytes))
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// Close cancels any in-flight request, stops the worker goroutine, and closes
// idle HTTP connections.
func (e *VictoriaMetricsEmitter) Close() {
	if e == nil {
		return
	}
	e.closeOnce.Do(func() {
		e.cancel()
		e.wg.Wait()
		e.client.CloseIdleConnections()
	})
}
