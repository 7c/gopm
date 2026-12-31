package telemetry

import (
	"fmt"
	"net"
	"os"
	"time"

	"github.com/7c/gopm/internal/protocol"
)

// TelegrafEmitter sends process metrics to Telegraf via UDP in InfluxDB line protocol.
type TelegrafEmitter struct {
	conn        *net.UDPConn
	measurement string
	hostname    string
}

// NewTelegrafEmitter creates a new emitter. addr is the resolved UDP address.
func NewTelegrafEmitter(addr *net.UDPAddr, measurement string) (*TelegrafEmitter, error) {
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		return nil, fmt.Errorf("telegraf dial: %w", err)
	}
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "unknown"
	}
	return &TelegrafEmitter{
		conn:        conn,
		measurement: measurement,
		hostname:    hostname,
	}, nil
}

// DaemonCounters carries daemon-wide totals for the summary line.
type DaemonCounters struct {
	RPCCallsByMethod  map[string]uint64
	RPCErrors         uint64
	StateSaves        uint64
	StateSaveFailures uint64
	ResurrectCount    uint64
	ZombieDetections  uint64
	MonitorStales     uint64
	RestartCancels    uint64
}

// Emit sends metrics for all processes and a daemon summary line.
func (e *TelegrafEmitter) Emit(procs []protocol.ProcessInfo, daemonUptime time.Duration, dc DaemonCounters) {
	if e == nil || e.conn == nil {
		return
	}
	payload := formatInfluxPayload(procs, daemonUptime, dc, e.measurement, e.hostname, false, time.Now().UnixNano())
	e.conn.Write([]byte(payload)) // fire-and-forget
}

// Close closes the UDP connection.
func (e *TelegrafEmitter) Close() {
	if e != nil && e.conn != nil {
		e.conn.Close()
	}
}
