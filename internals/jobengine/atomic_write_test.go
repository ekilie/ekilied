package jobengine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteSecretFileSetsPrivateMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sites", "demo", ".env")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Simulate a file created by an older daemon.
	if err := os.WriteFile(path, []byte("OLD=1\n"), 0644); err != nil {
		t.Fatalf("seed env: %v", err)
	}

	if err := writeSecretFile(path, []byte("SECRET=value\n")); err != nil {
		t.Fatalf("writeSecretFile: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("mode = %o, want 600", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "SECRET=value\n" {
		t.Fatalf("content = %q, want the new secret", data)
	}
	assertNoTempFiles(t, filepath.Dir(path))
}

func TestWriteSecretFileCreatesPrivateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", ".env")
	if err := writeSecretFile(path, []byte("A=1\n")); err != nil {
		t.Fatalf("writeSecretFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("mode = %o, want 600", got)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Fatalf("stat parent: %v", err)
	} else if got := info.Mode().Perm(); got != 0755 {
		t.Fatalf("parent mode = %o, want 755", got)
	}
}

func TestWriteExecutableFileSetsOwnerOnlyMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".ekilie-deploy")
	if err := writeExecutableFile(path, []byte("#!/bin/bash\necho deploy\n")); err != nil {
		t.Fatalf("writeExecutableFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0700 {
		t.Fatalf("mode = %o, want 700", got)
	}
	assertNoTempFiles(t, filepath.Dir(path))
}

func TestWriteFileAtomicKeepsPreviousFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	const original = "ORIGINAL=1\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	injected := errors.New("injected failure before rename")
	err := writeFileAtomicWith(path, []byte("TRUNCATED=1\n"), 0600, func(tmpPath string) error {
		// The new content must be fully written to the temp file before the
		// failure. The final path must still hold the old content.
		data, readErr := os.ReadFile(tmpPath)
		if readErr != nil {
			t.Fatalf("read temp: %v", readErr)
		}
		if string(data) != "TRUNCATED=1\n" {
			t.Fatalf("temp content = %q", data)
		}
		return injected
	})
	if !errors.Is(err, injected) {
		t.Fatalf("err = %v, want the injected error", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read final: %v", err)
	}
	if string(data) != original {
		t.Fatalf("final content = %q, want the original content", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat final: %v", err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("final mode = %o, want 600", got)
	}
	assertNoTempFiles(t, dir)
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}
