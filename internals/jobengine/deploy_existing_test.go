package jobengine

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDirIsEmpty(t *testing.T) {
	dir := t.TempDir()
	empty, err := dirIsEmpty(filepath.Join(dir, "missing"))
	if err != nil || !empty {
		t.Fatalf("missing dir: empty=%v err=%v", empty, err)
	}
	empty, err = dirIsEmpty(dir)
	if err != nil || !empty {
		t.Fatalf("empty dir: empty=%v err=%v", empty, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("A=1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	empty, err = dirIsEmpty(dir)
	if err != nil || empty {
		t.Fatalf("non-empty dir: empty=%v err=%v", empty, err)
	}
}

// Regression test for ekilie/cloud#463: saving .env before the first deploy
// left a non-empty current directory, and git clone refused to use it.
func TestInitRepoInExistingDirPreservesEnv(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()

	src := t.TempDir()
	if err := runGit(ctx, src, []string{"init", "-q", "-b", "main"}, nil, io.Discard); err != nil {
		t.Fatalf("init source: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runGit(ctx, src, []string{"add", "."}, nil, io.Discard); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := runGit(ctx, src, []string{
		"-c", "user.email=test@example.com",
		"-c", "user.name=Test",
		"commit", "-q", "-m", "init",
	}, nil, io.Discard); err != nil {
		t.Fatalf("commit: %v", err)
	}

	bare := filepath.Join(t.TempDir(), "repo.git")
	if err := runGit(ctx, "", []string{"clone", "-q", "--bare", src, bare}, nil, io.Discard); err != nil {
		t.Fatalf("bare clone: %v", err)
	}

	target := filepath.Join(t.TempDir(), "current")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, ".env"), []byte("SECRET=keep\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := initRepoInExistingDir(ctx, target, bare, bare, "main", "", nil, io.Discard); err != nil {
		t.Fatalf("initRepoInExistingDir: %v", err)
	}

	if _, err := os.Stat(filepath.Join(target, ".git")); err != nil {
		t.Fatalf("checkout missing .git: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "README.md")); err != nil {
		t.Fatalf("tracked file missing: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(target, ".env"))
	if err != nil {
		t.Fatalf("read .env: %v", err)
	}
	if string(data) != "SECRET=keep\n" {
		t.Fatalf(".env was changed: %q", data)
	}
}
