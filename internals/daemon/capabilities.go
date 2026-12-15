package daemon

import (
	"os/exec"
	"sync"
	"time"

	"github.com/ekilie/ekilied/internals/dtos"
	"github.com/ekilie/ekilied/internals/models"
)

// capabilityProbe maps a reported capability name to the binary whose
// presence in PATH decides availability. Availability means the executable
// is present; it does not mean the binary was run successfully.
var capabilityProbes = []struct {
	name   string
	binary string
}{
	{name: "nginx", binary: "nginx"},
	{name: "node", binary: "node"},
	{name: "npm", binary: "npm"},
	{name: "docker", binary: "docker"},
	{name: "certbot", binary: "certbot"},
	{name: "git", binary: "git"},
	{name: "systemd", binary: "systemctl"},
	{name: "php", binary: "php"},
	{name: "composer", binary: "composer"},
	{name: "sshnitch", binary: "sshnitch"},
}

// builtinCapabilities are always reported available. They describe daemon
// features, not host binaries, so no PATH probe applies.
var builtinCapabilities = []string{"ssh_key_sync", "system_dns_repair"}

// lookPath is a var so tests can stub PATH lookups, mirroring lookPathPM2 in
// internals/jobengine.
var lookPath = exec.LookPath

// capabilities returns the capability scan for this daemon boot, running the
// scan at most once however many callers ask (registration, then startup
// persistence). Callers get a copy so mutating the result cannot corrupt the
// cache shared for the rest of the boot.
func (e *Ekilied) capabilities() []dtos.Capability {
	e.capsOnce.Do(func() {
		e.capsCache = scanCapabilities()
	})
	out := make([]dtos.Capability, len(e.capsCache))
	copy(out, e.capsCache)
	return out
}

// scanCapabilities probes every host binary concurrently and reports the
// results in probe order, with the builtin capabilities appended.
//
// Probes use exec.LookPath only: no process is spawned, so a slow or hung
// binary (for example a wedged docker CLI) cannot stall daemon startup, and
// the whole scan takes roughly the slowest PATH lookup rather than the sum
// of nine sequential `--version` executions. Version is intentionally left
// empty: nothing displays it and the previous `--version` runs discarded
// their output, so executing the binaries bought nothing.
func scanCapabilities() []dtos.Capability {
	log.Debug("detecting capabilities", "event", "capabilities_detect")
	started := time.Now()

	results := make([]dtos.Capability, len(capabilityProbes))
	var wg sync.WaitGroup
	for i, probe := range capabilityProbes {
		wg.Add(1)
		go func(i int, name, binary string) {
			defer wg.Done()
			probeStart := time.Now()
			_, err := lookPath(binary)
			available := err == nil
			results[i] = dtos.Capability{Name: name, Available: available}
			log.Debug("capability probed", "event", "capability_probe", "name", name, "binary", binary, "available", available, "duration_ms", time.Since(probeStart).Milliseconds())
		}(i, probe.name, probe.binary)
	}
	wg.Wait()

	for _, name := range builtinCapabilities {
		results = append(results, dtos.Capability{Name: name, Available: true})
	}

	log.Debug("capabilities scanned", "event", "capabilities_scanned", "count", len(results), "duration_ms", time.Since(started).Milliseconds())
	return results
}

// persistCapabilities replaces the locally stored capability rows with caps
// and logs each availability outcome. It runs once per boot from Start with
// the same scan registration already reported to the control plane.
func (e *Ekilied) persistCapabilities(caps []dtos.Capability) {
	if e.db == nil {
		log.Warn("capability persistence skipped without database", "event", "capabilities_persist_skipped")
		return
	}
	for i := range caps {
		row := models.Capability{
			Name:      caps[i].Name,
			Version:   caps[i].Version,
			Available: caps[i].Available,
		}
		e.db.Where("name = ?", row.Name).Delete(&models.Capability{})
		e.db.Create(&row)
		if row.Available {
			log.Debug("capability available", "event", "capability", "name", row.Name, "available", true)
		} else {
			log.Debug("capability unavailable", "event", "capability", "name", row.Name, "available", false)
		}
	}
}
