package jobengine

import (
	"fmt"
	"os"
	"path/filepath"
)

// writeSecretFile writes a file that contains secrets (env content, copied
// env.example, and so on) with 0600 permissions.
func writeSecretFile(path string, data []byte) error {
	return writeFileAtomic(path, data, 0600)
}

// writeExecutableFile writes a root-owned script with 0700 permissions. The
// deploy script can embed tokens, so other local users must not read it.
func writeExecutableFile(path string, data []byte) error {
	return writeFileAtomic(path, data, 0700)
}

// writeFileAtomic writes data to path through a temporary file in the same
// directory, then renames it into place and fsyncs the parent directory. A
// crash mid-write leaves the previous file intact instead of a truncated one.
//
// goos: unix. The daemon runs on Linux; callers on other platforms still get
// the atomic rename, and directory sync errors are ignored because not every
// filesystem supports it.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomicWith(path, data, perm, nil)
}

// writeFileAtomicWith is writeFileAtomic plus a test hook that runs after the
// temporary file is fully written and synced but before the rename. Returning
// an error from the hook simulates a crash or a failed rename without touching
// the final path.
func writeFileAtomicWith(path string, data []byte, perm os.FileMode, beforeRename func(tmpPath string) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}

	// CreateTemp already uses 0600. That keeps the temporary file private even
	// before the final chmod, so secrets are never world-readable.
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file for %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file for %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file for %s: %w", path, err)
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return fmt.Errorf("chmod temp file for %s: %w", path, err)
	}

	if beforeRename != nil {
		if err := beforeRename(tmpPath); err != nil {
			return err
		}
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file to %s: %w", path, err)
	}
	renamed = true

	// Best effort: the rename is already durable on most filesystems, and a
	// directory sync failure should not fail the job.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
