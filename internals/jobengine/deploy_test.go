package jobengine

import (
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizeRepoURL(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		github  bool
		wantErr bool
	}{
		{
			name:   "https credentials stripped",
			in:     "https://user:secret@github.com/owner/repo.git",
			want:   "https://github.com/owner/repo.git",
			github: true,
		},
		{
			name:   "github ssh converted to https",
			in:     "git@github.com:owner/repo.git",
			want:   "https://github.com/owner/repo.git",
			github: true,
		},
		{
			name:   "non github ssh kept",
			in:     "git@gitlab.com:owner/repo.git",
			want:   "git@gitlab.com:owner/repo.git",
			github: false,
		},
		{
			name:    "empty rejected",
			in:      "",
			wantErr: true,
		},
		{
			name:    "invalid rejected",
			in:      "not a url",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, github, err := sanitizeRepoURL(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want || github != tt.github {
				t.Errorf("got %q github=%v, want %q github=%v", got, github, tt.want, tt.github)
			}
		})
	}
}

func TestGitAuthUsesAskPassWithoutTokenInEnv(t *testing.T) {
	const token = "ghs_exampletokenvalue1234567890"
	auth, err := newGitAuth("https://github.com/owner/repo.git", token, true)
	if err != nil {
		t.Fatalf("newGitAuth: %v", err)
	}
	defer auth.cleanup()

	joined := strings.Join(auth.Env, "\n")
	if strings.Contains(joined, token) {
		t.Error("raw token must not appear in the git environment")
	}
	if !strings.Contains(auth.URL, "x-access-token@github.com") {
		t.Fatalf("auth URL = %q, want the x-access-token username", auth.URL)
	}
	if strings.Contains(auth.URL, token) {
		t.Fatalf("auth URL contains the token: %q", auth.URL)
	}

	var script string
	for _, env := range auth.Env {
		if strings.HasPrefix(env, "GIT_ASKPASS=") {
			script = strings.TrimPrefix(env, "GIT_ASKPASS=")
		}
	}
	if script == "" {
		t.Fatal("GIT_ASKPASS is missing")
	}

	scriptInfo, err := os.Stat(script)
	if err != nil {
		t.Fatalf("stat askpass: %v", err)
	}
	if got := scriptInfo.Mode().Perm(); got != 0700 {
		t.Fatalf("askpass mode = %o, want 700", got)
	}

	tokenPath := filepath.Join(filepath.Dir(script), "token")
	tokenInfo, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if got := tokenInfo.Mode().Perm(); got != 0600 {
		t.Fatalf("token file mode = %o, want 600", got)
	}

	out, err := exec.Command("/bin/sh", script).Output()
	if err != nil {
		t.Fatalf("run askpass: %v", err)
	}
	if string(out) != token {
		t.Fatalf("askpass output = %q, want the token", out)
	}

	dir := filepath.Dir(script)
	auth.cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("askpass dir still exists after cleanup: %v", err)
	}
}

func TestGitAuthSkipsNonGitHubHosts(t *testing.T) {
	const token = "ghs_exampletokenvalue1234567890"
	auth, err := newGitAuth("https://gitlab.com/owner/repo.git", token, false)
	if err != nil {
		t.Fatalf("newGitAuth: %v", err)
	}
	defer auth.cleanup()
	if auth.URL != "https://gitlab.com/owner/repo.git" {
		t.Fatalf("auth URL = %q, want the clean URL", auth.URL)
	}
	if len(auth.Env) != 0 {
		t.Fatalf("env = %v, want empty for a non-GitHub host", auth.Env)
	}
}

func TestGitAuthWithoutTokenLeavesURLClean(t *testing.T) {
	auth, err := newGitAuth("https://github.com/owner/repo.git", "", true)
	if err != nil {
		t.Fatalf("newGitAuth: %v", err)
	}
	defer auth.cleanup()
	if auth.URL != "https://github.com/owner/repo.git" || len(auth.Env) != 0 {
		t.Fatalf("auth = %+v, want a clean URL and no env", auth)
	}
}

func TestScrubLogLineHidesCredentialShapes(t *testing.T) {
	const token = "ghs_exampletokenvalue1234567890"
	lines := []string{
		"fatal: unable to access 'https://x-access-token:" + token + "@github.com/o/r.git/'",
		"Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)),
		"plain " + token + " token",
	}
	for _, line := range lines {
		got := scrubLogLine(line)
		if strings.Contains(got, token) {
			t.Fatalf("scrubbed line leaked token: %s", got)
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("scrubbed line missing marker: %s", got)
		}
	}
}

func TestRedactingWriterHidesSecrets(t *testing.T) {
	const token = "ghs_exampletokenvalue1234567890"
	var buf bytes.Buffer
	w := newRedactingWriter(&buf, token)

	_, _ = w.Write([]byte("fatal: unable to access 'https://x-access-token:" + token + "@github.com/o/r.git/'\n"))
	_, _ = w.Write([]byte("Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)) + "\n"))
	_, _ = w.Write([]byte("plain " + token + " token\n"))

	out := buf.String()
	if strings.Contains(out, token) {
		t.Fatalf("token leaked in output: %s", out)
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected redaction marker in output: %s", out)
	}
}

func TestRedactingWriterKeepsOrdinaryOutput(t *testing.T) {
	var buf bytes.Buffer
	w := newRedactingWriter(&buf, "")
	_, _ = w.Write([]byte("Cloning into 'repo'...\n"))
	if got := buf.String(); got != "Cloning into 'repo'...\n" {
		t.Errorf("ordinary output changed: %q", got)
	}
}
