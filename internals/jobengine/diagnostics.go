package jobengine

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ekilie/ekilied/internals/config"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"
)

func (e *JobEngine) runDiagnostics(ctx context.Context, jobID uint, action string, lb *LogBatcher, logf func(string, ...any)) {
	logf("[diag] gathering server metrics...")
	diagStarted := time.Now()

	hostname, _ := os.Hostname()
	logf("[diag] hostname: %s", hostname)
	logf("[diag] daemon version: %s (commit: %s)", config.Version, config.Commit)

	// ── CPU ──
	logf("[diag] collecting CPU info...")
	cpuInfo, _ := cpu.Info()
	cpuModel := ""
	if len(cpuInfo) > 0 {
		cpuModel = cpuInfo[0].ModelName
		logf("[diag]   model: %s", cpuModel)
	}
	cores, _ := cpu.Counts(true)
	logical, _ := cpu.Counts(false)
	logf("[diag]   cores: %d physical / %d logical", cores, logical)
	cpuPct, _ := cpu.Percent(200*time.Millisecond, false)
	if len(cpuPct) > 0 {
		logf("[diag]   usage: %.1f%%", cpuPct[0])
	}

	// ── Memory ──
	logf("[diag] collecting memory info...")
	memInfo, _ := mem.VirtualMemory()
	if memInfo != nil {
		logf("[diag]   total: %s", fmtBytes(memInfo.Total))
		logf("[diag]   used:  %s (%.1f%%)", fmtBytes(memInfo.Used), memInfo.UsedPercent)
		logf("[diag]   free:  %s", fmtBytes(memInfo.Free))
	}

	// ── Disk ──
	logf("[diag] collecting disk info...")
	diskInfo, _ := disk.Usage("/")
	if diskInfo != nil {
		logf("[diag]   total: %s", fmtBytes(diskInfo.Total))
		logf("[diag]   used:  %s (%.1f%%)", fmtBytes(diskInfo.Used), diskInfo.UsedPercent)
		logf("[diag]   free:  %s", fmtBytes(diskInfo.Free))
	}

	// ── Load ──
	logf("[diag] collecting load averages...")
	loadAvg, _ := load.Avg()
	if loadAvg != nil {
		logf("[diag]   1 min:  %.2f", loadAvg.Load1)
		logf("[diag]   5 min:  %.2f", loadAvg.Load5)
		logf("[diag]   15 min: %.2f", loadAvg.Load15)
	}

	// ── Uptime ──
	logf("[diag] collecting uptime...")
	upSeconds, upErr := host.Uptime()
	days := upSeconds / 86400
	hours := (upSeconds % 86400) / 3600
	mins := (upSeconds % 3600) / 60
	logf("[diag]   uptime: %dd %dh %dm (%d seconds)", days, hours, mins, upSeconds)

	// ── OS ──
	logf("[diag] collecting OS info...")
	hostInfo, _ := host.Info()
	if hostInfo != nil {
		logf("[diag]   os:       %s", hostInfo.OS)
		logf("[diag]   platform: %s %s", hostInfo.Platform, hostInfo.PlatformVersion)
		logf("[diag]   kernel:   %s", hostInfo.KernelVersion)
	}

	// ── Network ──
	logf("[diag] collecting network I/O...")
	netIO, _ := net.IOCounters(false)
	if len(netIO) > 0 {
		logf("[diag]   bytes sent:    %s", fmtBytes(netIO[0].BytesSent))
		logf("[diag]   bytes received: %s", fmtBytes(netIO[0].BytesRecv))
		logf("[diag]   packets sent:  %d", netIO[0].PacketsSent)
		logf("[diag]   packets recv:  %d", netIO[0].PacketsRecv)
	}

	duration := time.Since(diagStarted)
	logf("[diag] diagnostics complete in %v", duration)
	// One final flush only: the batcher still streams every 50ms via its
	// flush loop, and diagnostics finishes in well under a second, so
	// per-section flushes added churn without showing logs any sooner.
	lb.flushNow()

	result := buildDiagnosticsResult(diagnosticsInputs{
		hostname:      hostname,
		version:       config.Version,
		duration:      duration,
		cpuPercent:    cpuPct,
		cpuCount:      cores,
		cpuModel:      cpuModel,
		mem:           memInfo,
		disk:          diskInfo,
		load:          loadAvg,
		uptimeSeconds: upSeconds,
		uptimeOK:      upErr == nil,
		hostInfo:      hostInfo,
	})
	if err := e.client.CompleteJob(ctx, jobID, "success", "", action, result); err != nil {
		log.Printf("complete job %d failed: %v", jobID, err)
	}
}

// diagnosticsSchemaVersion versions the diagnostics result payload. The
// control plane persists result JSON verbatim, so consumers key off this
// version (and the presence of numeric fields) instead of parsing strings.
const diagnosticsSchemaVersion = 2

// diagnosticsInputs carries one collection pass into buildDiagnosticsResult.
// Nil or empty fields mean "not collected on this host" and are omitted from
// the payload, never reported as a sentinel such as "unknown".
type diagnosticsInputs struct {
	hostname      string
	version       string
	duration      time.Duration
	cpuPercent    []float64
	cpuCount      int
	cpuModel      string
	mem           *mem.VirtualMemoryStat
	disk          *disk.UsageStat
	load          *load.AvgStat
	uptimeSeconds uint64
	uptimeOK      bool
	hostInfo      *host.InfoStat
}

// buildDiagnosticsResult assembles the schema v2 diagnostics payload.
//
// Usage and byte counts are numeric (cpu_percent, memory_percent,
// disk_percent, *_bytes) so the backend can aggregate, graph, and alert
// without string parsing; names match the heartbeat metrics where they
// overlap. The legacy display strings (cpu_usage, memory, disk) are kept
// alongside their numeric counterparts, formatted exactly as before, so
// dashboards predating schema v2 keep rendering during rollout; they are
// omitted (not "unknown") when the underlying value is unavailable. The
// numeric fields are canonical.
func buildDiagnosticsResult(in diagnosticsInputs) map[string]any {
	result := map[string]any{
		"schema_version": diagnosticsSchemaVersion,
		"ok":             true,
		"total_ms":       in.duration.Milliseconds(),
		"version":        in.version,
	}
	if in.hostname != "" {
		result["hostname"] = in.hostname
	}
	if len(in.cpuPercent) > 0 {
		result["cpu_percent"] = in.cpuPercent[0]
		result["cpu_usage"] = fmt.Sprintf("%.1f%%", in.cpuPercent[0])
	}
	if in.cpuCount > 0 {
		result["cpu_count"] = in.cpuCount
	}
	if in.cpuModel != "" {
		result["cpu_model"] = in.cpuModel
	}
	if in.mem != nil {
		result["memory_percent"] = in.mem.UsedPercent
		result["memory"] = fmt.Sprintf("%.1f%%", in.mem.UsedPercent)
		result["memory_total_bytes"] = in.mem.Total
		result["memory_used_bytes"] = in.mem.Used
		result["memory_avail_bytes"] = in.mem.Available
		result["memory_free_bytes"] = in.mem.Free
	}
	if in.disk != nil {
		result["disk_percent"] = in.disk.UsedPercent
		result["disk"] = fmt.Sprintf("%.1f%%", in.disk.UsedPercent)
		result["disk_total_bytes"] = in.disk.Total
		result["disk_used_bytes"] = in.disk.Used
		result["disk_free_bytes"] = in.disk.Free
	}
	if in.load != nil {
		result["load_1"] = in.load.Load1
		result["load_5"] = in.load.Load5
		result["load_15"] = in.load.Load15
	}
	if in.uptimeOK {
		result["uptime_s"] = in.uptimeSeconds
	}
	if in.hostInfo != nil {
		if in.hostInfo.OS != "" {
			result["os"] = in.hostInfo.OS
		}
		if platform := strings.TrimSpace(in.hostInfo.Platform + " " + in.hostInfo.PlatformVersion); platform != "" {
			result["platform"] = platform
		}
		if in.hostInfo.KernelVersion != "" {
			result["kernel"] = in.hostInfo.KernelVersion
		}
	}
	return result
}
