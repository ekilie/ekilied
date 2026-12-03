package jobengine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCertificateDomainsIn(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b.example.com", "a.example.com"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	// Files like certbot's README are not lineages.
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	got := certificateDomainsIn(dir)
	want := "a.example.com,b.example.com"
	if strings.Join(got, ",") != want {
		t.Fatalf("certificateDomainsIn = %v, want %s", got, want)
	}

	// A missing directory reports an empty, non-nil list so the control plane
	// can tell "none present" from "not reported".
	missing := certificateDomainsIn(filepath.Join(dir, "does-not-exist"))
	if missing == nil {
		t.Fatal("expected a non-nil empty slice for a missing directory")
	}
	if len(missing) != 0 {
		t.Fatalf("expected no domains, got %v", missing)
	}
}
