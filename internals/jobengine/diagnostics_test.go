package jobengine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
)

// marshalDiagnostics renders a payload the way CompleteJob sends it, then
// decodes it back into generic maps so assertions check the wire types
// (numbers as numbers), not Go types.
func marshalDiagnostics(t *testing.T, in diagnosticsInputs) (map[string]any, string) {
	t.Helper()
	raw, err := json.Marshal(buildDiagnosticsResult(in))
	if err != nil {
		t.Fatalf("marshal diagnostics result: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal diagnostics result: %v", err)
	}
	return decoded, string(raw)
}

func assertKeys(t *testing.T, got map[string]any, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("diagnostics keys = %v, want exactly %v", keysOf(got), want)
	}
	for _, key := range want {
		if _, ok := got[key]; !ok {
			t.Fatalf("diagnostics keys = %v, missing %q (want %v)", keysOf(got), key, want)
		}
	}
}

func keysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// Golden test for ekilie/ekilied#34: a full collection pass must produce
// numeric usage fields and byte counts that consumers can use without
// parsing formatted strings.
func TestBuildDiagnosticsResultNumericGolden(t *testing.T) {
	decoded, raw := marshalDiagnostics(t, diagnosticsInputs{
		hostname:      "probe-1",
		version:       "9.9.9",
		duration:      250 * time.Millisecond,
		cpuPercent:    []float64{12.3},
		cpuCount:      4,
		cpuModel:      "Virtual CPU",
		mem:           &mem.VirtualMemoryStat{Total: 16 << 30, Used: 8 << 30, Available: 7 << 30, Free: 1 << 30, UsedPercent: 50.5},
		disk:          &disk.UsageStat{Total: 100 << 30, Used: 40 << 30, Free: 60 << 30, UsedPercent: 66.6},
		load:          &load.AvgStat{Load1: 1.5, Load5: 2.5, Load15: 3.5},
		uptimeSeconds: 90061,
		uptimeOK:      true,
		hostInfo:      &host.InfoStat{OS: "linux", Platform: "ubuntu", PlatformVersion: "24.04", KernelVersion: "6.8.0"},
	})

	assertKeys(t, decoded, []string{
		"schema_version", "ok", "total_ms", "version", "hostname",
		"cpu_percent", "cpu_usage", "cpu_count", "cpu_model",
		"memory_percent", "memory", "memory_total_bytes", "memory_used_bytes", "memory_avail_bytes", "memory_free_bytes",
		"disk_percent", "disk", "disk_total_bytes", "disk_used_bytes", "disk_free_bytes",
		"load_1", "load_5", "load_15", "uptime_s", "os", "platform", "kernel",
	})

	wantNumbers := map[string]float64{
		"schema_version":     2,
		"total_ms":           250,
		"cpu_percent":        12.3,
		"cpu_count":          4,
		"memory_percent":     50.5,
		"memory_total_bytes": 16 << 30,
		"memory_used_bytes":  8 << 30,
		"memory_avail_bytes": 7 << 30,
		"memory_free_bytes":  1 << 30,
		"disk_percent":       66.6,
		"disk_total_bytes":   100 << 30,
		"disk_used_bytes":    40 << 30,
		"disk_free_bytes":    60 << 30,
		"load_1":             1.5,
		"load_5":             2.5,
		"load_15":            3.5,
		"uptime_s":           90061,
	}
	for key, want := range wantNumbers {
		got, ok := decoded[key].(float64)
		if !ok {
			t.Errorf("%s = %T (%v), want number %v", key, decoded[key], decoded[key], want)
			continue
		}
		if got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}

	// Legacy display strings ride alongside the numeric values.
	wantStrings := map[string]string{
		"version":   "9.9.9",
		"hostname":  "probe-1",
		"cpu_usage": "12.3%",
		"memory":    "50.5%",
		"disk":      "66.6%",
		"cpu_model": "Virtual CPU",
		"os":        "linux",
		"platform":  "ubuntu 24.04",
		"kernel":    "6.8.0",
	}
	for key, want := range wantStrings {
		if got := decoded[key]; got != want {
			t.Errorf("%s = %v, want %q", key, got, want)
		}
	}
	if decoded["ok"] != true {
		t.Errorf("ok = %v, want true", decoded["ok"])
	}
	if strings.Contains(raw, "unknown") {
		t.Errorf("payload contains unknown sentinel: %s", raw)
	}
}

// When gopsutil cannot collect a section, the field must be absent rather
// than a sentinel string or a misleading zero.
func TestBuildDiagnosticsResultOmitsUnavailableValues(t *testing.T) {
	decoded, raw := marshalDiagnostics(t, diagnosticsInputs{
		hostname:      "probe-1",
		version:       "9.9.9",
		duration:      10 * time.Millisecond,
		uptimeSeconds: 999, // present but invalid: uptimeOK is false
		uptimeOK:      false,
	})

	assertKeys(t, decoded, []string{"schema_version", "ok", "total_ms", "version", "hostname"})
	if strings.Contains(raw, "unknown") {
		t.Errorf("payload contains unknown sentinel: %s", raw)
	}
}

func TestBuildDiagnosticsResultPartialCollection(t *testing.T) {
	decoded, _ := marshalDiagnostics(t, diagnosticsInputs{
		hostname: "probe-1",
		version:  "9.9.9",
		duration: 10 * time.Millisecond,
		disk:     &disk.UsageStat{Total: 100 << 30, Used: 40 << 30, Free: 60 << 30, UsedPercent: 40.0},
	})

	assertKeys(t, decoded, []string{
		"schema_version", "ok", "total_ms", "version", "hostname",
		"disk_percent", "disk", "disk_total_bytes", "disk_used_bytes", "disk_free_bytes",
	})
	if got := decoded["disk_percent"]; got != float64(40.0) {
		t.Errorf("disk_percent = %v (%T), want 40", got, got)
	}
	if got := decoded["disk"]; got != "40.0%" {
		t.Errorf("disk = %v, want 40.0%%", got)
	}
}
