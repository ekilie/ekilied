package jobengine

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// pm2StartupUnit is the systemd unit pm2 generates for the root user.
const pm2StartupUnit = "/etc/systemd/system/pm2-root.service"

// pm2Home is the PM2_HOME shared by the daemon and every site process. Site
// deploys run with a per-site HOME so build caches stay isolated, and pm2
// derives PM2_HOME from HOME unless it is set explicitly. Without a shared
// value each site would start its own pm2 daemon and the boot unit would
// resurrect none of them.
func pm2Home() string {
	if home := strings.TrimSpace(os.Getenv("PM2_HOME")); home != "" {
		return home
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".pm2")
	}
	return "/root/.pm2"
}

// pm2 hooks are variables so tests can stub process execution.
var (
	lookPathPM2 = exec.LookPath
	runPM2      = func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "pm2", args...)
		cmd.Env = append(os.Environ(), "PM2_HOME="+pm2Home())
		return cmd.CombinedOutput()
	}
	pm2UnitExists = func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
)

// EnsurePM2Persistence installs pm2's boot unit when pm2 is present and
// persists processes that are already running. It never saves an empty list:
// after a reboot without a boot unit that would overwrite the dump resurrect
// needs. Safe to call on every startup.
func EnsurePM2Persistence(ctx context.Context) {
	// Startup must not block on pm2 (jlist spawns the daemon on first use).
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := lookPathPM2("pm2"); err != nil {
		return
	}
	ensurePM2Startup(ctx, log.Printf)

	// The daemon restarts do not reboot the host, so processes started before
	// this build may still be running without ever being saved. Persist them
	// now so they return at the next boot too.
	count, err := pm2ProcessCount(ctx)
	if err != nil {
		log.Printf("[pm2] could not list processes: %v", err)
		return
	}
	if count == 0 {
		return
	}
	if out, err := runPM2(ctx, "save"); err != nil {
		log.Printf("[pm2] could not save the process list: %v (%s)", err, strings.TrimSpace(string(out)))
		return
	}
	log.Printf("[pm2] saved %d running process(es) for the next boot", count)
}

// persistPM2State saves the current process list and makes sure the boot unit
// exists. Called after a successful deploy, when the list reflects running
// sites. Best effort: failures are logged, never returned.
func persistPM2State(ctx context.Context, logf func(string, ...any)) {
	if _, err := lookPathPM2("pm2"); err != nil {
		return
	}
	if out, err := runPM2(ctx, "save"); err != nil {
		logf("[pm2] could not save the process list: %v (%s)", err, strings.TrimSpace(string(out)))
		return
	}
	ensurePM2Startup(ctx, logf)
}

// ensurePM2Startup installs and enables the systemd unit that runs pm2
// resurrect at boot. Idempotent: an existing unit is left alone.
func ensurePM2Startup(ctx context.Context, logf func(string, ...any)) {
	if _, err := lookPathPM2("pm2"); err != nil {
		return
	}
	if pm2UnitExists(pm2StartupUnit) {
		return
	}
	if out, err := runPM2(ctx, "startup", "systemd", "-u", "root", "--hp", "/root"); err != nil {
		logf("[pm2] could not install the startup unit: %v (%s)", err, strings.TrimSpace(string(out)))
		return
	}
	_ = exec.CommandContext(ctx, "systemctl", "enable", "pm2-root").Run()
	logf("[pm2] startup unit installed; sites will be restored after a reboot")
}

// pm2ProcessCount returns how many processes pm2 currently tracks.
func pm2ProcessCount(ctx context.Context) (int, error) {
	out, err := runPM2(ctx, "jlist")
	if err != nil {
		return 0, err
	}
	return parsePM2List(out), nil
}

// parsePM2List counts entries in pm2's JSON output. Warnings pm2 prints before
// the array may themselves contain brackets, so every candidate start is tried.
func parsePM2List(out []byte) int {
	for start := bytes.IndexByte(out, '['); start >= 0; {
		var procs []json.RawMessage
		dec := json.NewDecoder(bytes.NewReader(out[start:]))
		if err := dec.Decode(&procs); err == nil {
			return len(procs)
		}
		next := bytes.IndexByte(out[start+1:], '[')
		if next < 0 {
			break
		}
		start += 1 + next
	}
	return 0
}
