package telemetry

import (
	"fmt"
	"strings"
	"time"

	"github.com/7c/gopm/internal/protocol"
)

// formatInfluxPayload encodes per-process metrics, the daemon summary line, and
// per-method RPC counters in InfluxDB line protocol.
//
// When includeHostOnProcess is true (used for direct VictoriaMetrics HTTP
// ingestion, where there is no Telegraf agent injecting a global host tag),
// each per-process line includes `host=<hostname>` alongside `name`, `id`, and
// `status`.
func formatInfluxPayload(
	procs []protocol.ProcessInfo,
	daemonUptime time.Duration,
	dc DaemonCounters,
	measurement string,
	hostname string,
	includeHostOnProcess bool,
	now int64,
) string {
	var lines []string

	var total, online, stopped, errored int
	var totalChildren int
	for _, p := range procs {
		total++
		switch p.Status {
		case protocol.StatusOnline:
			online++
		case protocol.StatusStopped:
			stopped++
		case protocol.StatusErrored:
			errored++
		}
		totalChildren += p.ChildCount
		lines = append(lines, formatProcessLine(p, measurement, hostname, includeHostOnProcess, now))
	}

	// Daemon summary line — core counts
	daemonFields := fmt.Sprintf(
		"processes_total=%di,processes_online=%di,processes_stopped=%di,processes_errored=%di,total_children=%di,daemon_uptime=%di,rpc_errors=%di,state_saves=%di,state_save_failures=%di,resurrect_count=%di,zombie_detections=%di,monitor_stales=%di,restart_cancels=%di",
		total, online, stopped, errored, totalChildren,
		int64(daemonUptime.Seconds()),
		dc.RPCErrors, dc.StateSaves, dc.StateSaveFailures,
		dc.ResurrectCount, dc.ZombieDetections, dc.MonitorStales, dc.RestartCancels,
	)
	lines = append(lines, fmt.Sprintf("%s_daemon,host=%s %s %d",
		measurement, escapeTag(hostname), daemonFields, now))

	// Per-method RPC call counters as their own series, tagged by method.
	for method, count := range dc.RPCCallsByMethod {
		lines = append(lines, fmt.Sprintf(
			"%s_rpc,host=%s,method=%s calls=%di %d",
			measurement, escapeTag(hostname), escapeTag(method), count, now))
	}

	return strings.Join(lines, "\n") + "\n"
}

func formatProcessLine(p protocol.ProcessInfo, measurement, hostname string, includeHost bool, now int64) string {
	var tags string
	if includeHost {
		tags = fmt.Sprintf("%s,host=%s,name=%s,id=%d,status=%s",
			measurement,
			escapeTag(hostname),
			escapeTag(p.Name),
			p.ID,
			escapeTag(string(p.Status)),
		)
	} else {
		tags = fmt.Sprintf("%s,name=%s,id=%d,status=%s",
			measurement,
			escapeTag(p.Name),
			p.ID,
			escapeTag(string(p.Status)),
		)
	}

	uptime := int64(0)
	if p.Status == protocol.StatusOnline && !p.Uptime.IsZero() {
		uptime = int64(time.Since(p.Uptime).Seconds())
	}

	// Common lifecycle fields emitted for every status.
	lifecycle := fmt.Sprintf(
		"restarts=%di,start_count=%di,stop_count=%di,crash_count=%di,user_restart_count=%di,supervisor_restart_count=%di,instance=%di,last_exit_code=%di,last_run_duration_ms=%di,restarts_since_reset=%di,in_restart_delay=%s,log_bytes_written=%di,log_rotations=%di,listener_count=%di",
		p.Restarts,
		p.StartCount, p.StopCount, p.CrashCount,
		p.UserRestartCount, p.SupervisorRestartCount,
		p.Instance,
		p.LastExitCode, p.LastRunDuration,
		p.RestartsSinceReset,
		boolField(p.InRestartDelay),
		p.LogBytesWritten, p.LogRotations,
		int64(len(p.Listeners)),
	)

	if p.Status == protocol.StatusOnline {
		return fmt.Sprintf(
			"%s pid=%di,cpu=%f,memory=%di,memory_peak=%di,uptime=%di,child_count=%di,%s %d",
			tags, p.PID, p.CPU, p.Memory, p.MemoryPeak, uptime, int64(p.ChildCount), lifecycle, now)
	}
	return fmt.Sprintf("%s %s %d", tags, lifecycle, now)
}

func boolField(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// escapeTag escapes special characters in InfluxDB line protocol tag values.
func escapeTag(s string) string {
	s = strings.ReplaceAll(s, " ", "\\ ")
	s = strings.ReplaceAll(s, ",", "\\,")
	s = strings.ReplaceAll(s, "=", "\\=")
	return s
}
