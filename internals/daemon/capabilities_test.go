package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ekilie/ekilied/internals/dtos"
	"github.com/ekilie/ekilied/internals/models"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// stubLookPath replaces the PATH lookup with one that reports the binaries in
// present as installed and everything else as missing. The returned counter
// records how many lookups happened (probes run concurrently, so it is
// atomic). The real lookup is restored when the test ends.
func stubLookPath(t *testing.T, present map[string]bool) *atomic.Int32 {
	t.Helper()
	orig := lookPath
	t.Cleanup(func() { lookPath = orig })

	var calls atomic.Int32
	lookPath = func(file string) (string, error) {
		calls.Add(1)
		if present[file] {
			return filepath.Join("/usr/bin", file), nil
		}
		return "", fmt.Errorf("%s: %w", file, exec.ErrNotFound)
	}
	return &calls
}

func TestScanCapabilitiesReportsLookPathPresenceInOrder(t *testing.T) {
	stubLookPath(t, map[string]bool{"nginx": true, "git": true, "systemctl": true, "sshnitch": true})

	caps := scanCapabilities()

	wantNames := []string{"nginx", "node", "npm", "docker", "certbot", "git", "systemd", "php", "composer", "sshnitch", "ssh_key_sync", "system_dns_repair"}
	if len(caps) != len(wantNames) {
		t.Fatalf("capabilities = %d, want %d: %+v", len(caps), len(wantNames), caps)
	}
	for i, want := range wantNames {
		if caps[i].Name != want {
			t.Fatalf("capabilities[%d].Name = %q, want %q (full: %+v)", i, caps[i].Name, want, caps)
		}
		if caps[i].Version != "" {
			t.Errorf("capabilities[%d] (%s).Version = %q, want empty", i, want, caps[i].Version)
		}
	}

	available := map[string]bool{}
	for _, c := range caps {
		available[c.Name] = c.Available
	}
	for _, name := range []string{"nginx", "git", "systemd", "sshnitch", "ssh_key_sync", "system_dns_repair"} {
		if !available[name] {
			t.Errorf("capability %q available = false, want true", name)
		}
	}
	for _, name := range []string{"node", "docker", "composer"} {
		if available[name] {
			t.Errorf("capability %q available = true, want false", name)
		}
	}
}

// Regression test for ekilie/ekilied#20: registration and startup must share
// a single scan per boot instead of probing every binary twice.
func TestCapabilitiesScansOncePerDaemon(t *testing.T) {
	calls := stubLookPath(t, map[string]bool{"docker": true})

	e := &Ekilied{}
	first := e.capabilities()
	second := e.capabilities()

	if got := calls.Load(); got != int32(len(capabilityProbes)) {
		t.Fatalf("lookPath calls after two capabilities() = %d, want %d (one scan)", got, len(capabilityProbes))
	}
	if len(first) != len(second) {
		t.Fatalf("capabilities lengths differ: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("capabilities()[%d] differs between calls: %+v vs %+v", i, first[i], second[i])
		}
	}

	// Mutating a returned slice must not corrupt the cached scan.
	first[0].Available = !first[0].Available
	third := e.capabilities()
	if third[0].Available == first[0].Available {
		t.Fatalf("capabilities() cache corrupted by caller mutation: %+v", third[0])
	}
	if got := calls.Load(); got != int32(len(capabilityProbes)) {
		t.Fatalf("lookPath calls after third capabilities() = %d, want %d", got, len(capabilityProbes))
	}
}

// Regression test for ekilie/ekilied#20: a binary that hangs when executed
// must not stall the scan. LookPath never executes it, so the scan returns
// promptly and the fake docker script is never run at all.
func TestScanCapabilitiesDoesNotExecuteHungBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake binary is unix-only")
	}

	dir := t.TempDir()
	marker := filepath.Join(dir, "docker-was-executed")
	script := "#!/bin/sh\ntouch " + marker + "\nsleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	started := time.Now()
	caps := scanCapabilities()
	elapsed := time.Since(started)

	if elapsed >= 5*time.Second {
		t.Fatalf("scan took %s with a hung docker binary, want well under 5s", elapsed)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("fake docker was executed (marker stat err = %v), want LookPath only", err)
	}

	found := false
	for _, c := range caps {
		if c.Name == "docker" {
			found = true
			if !c.Available {
				t.Errorf("docker available = false, want true for an executable fake in PATH")
			}
		}
	}
	if !found {
		t.Fatalf("docker capability missing from %+v", caps)
	}
}

func TestPersistCapabilitiesReplacesRows(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "capabilities.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&models.Capability{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	e := &Ekilied{db: db}
	e.persistCapabilities([]dtos.Capability{
		{Name: "docker", Available: true},
		{Name: "nginx", Available: false},
	})

	var rows []models.Capability
	if err := db.Find(&rows).Error; err != nil {
		t.Fatalf("find capabilities: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("capability rows = %d, want 2: %+v", len(rows), rows)
	}

	// A second persist (for example the next boot) replaces rows in place
	// instead of duplicating them.
	e.persistCapabilities([]dtos.Capability{
		{Name: "docker", Available: false},
		{Name: "nginx", Available: true},
	})

	var refreshed []models.Capability
	if err := db.Find(&refreshed).Error; err != nil {
		t.Fatalf("find refreshed capabilities: %v", err)
	}
	if len(refreshed) != 2 {
		t.Fatalf("capability rows after second persist = %d, want 2: %+v", len(refreshed), refreshed)
	}
	byName := map[string]bool{}
	for _, row := range refreshed {
		byName[row.Name] = row.Available
	}
	if byName["docker"] {
		t.Errorf("docker available = true after second persist, want false")
	}
	if !byName["nginx"] {
		t.Errorf("nginx available = false after second persist, want true")
	}
}
