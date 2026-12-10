package jobengine

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// writeEnvFile writes the .env file for a site from control plane params.
func writeEnvFile(siteName string, params map[string]any) error {
	envRaw, ok := params["env"]
	if !ok {
		return nil
	}
	env, ok := envRaw.(map[string]any)
	if !ok || len(env) == 0 {
		return nil
	}

	// Resolve inside the site's checkout directory; env_path may not be
	// absolute or escape it.
	envPath, err := resolveEnvPath(siteName, params)
	if err != nil {
		return err
	}

	// Ensure parent directory exists
	parentDir := filepath.Dir(envPath)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return fmt.Errorf("mkdir env dir: %w", err)
	}

	var buf []byte
	for k, v := range env {
		buf = append(buf, fmt.Appendf(nil, "%s=%v\n", k, v)...)
	}
	return writeSecretFile(envPath, buf)
}

// cloneRepo clones or pulls a git repository into the site's "current" directory.
//
// Authentication is passed to git through a GIT_ASKPASS helper (see
// newGitAuth), so the installation token never lands in .git/config, process
// arguments, or git output. The remote is always kept as the clean URL, which
// also repairs checkouts created by older daemons that embedded an expiring
// token in origin.
func cloneRepo(ctx context.Context, repoDir, repoURL, branch, gitToken, commitSHA string, lb *LogBatcher) error {
	cleanURL, isGitHub, err := sanitizeRepoURL(repoURL)
	if err != nil {
		return err
	}

	auth, err := newGitAuth(cleanURL, gitToken, isGitHub)
	if err != nil {
		return err
	}
	defer auth.cleanup()

	env := []string{
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		// Disable credential helpers so git cannot persist the askpass token
		// in a helper store.
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=credential.helper",
		"GIT_CONFIG_VALUE_0=",
	}
	env = append(env, auth.Env...)
	out := newRedactingWriter(lb, gitToken)

	ref := branch
	if ref == "" {
		ref = "HEAD"
	}

	// Fresh clone. A site can already contain untracked files such as .env
	// when the env tab is saved before the first deploy. git clone refuses a
	// non-empty destination, so initialise and fetch in that case.
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); os.IsNotExist(err) {
		empty, emptyErr := dirIsEmpty(repoDir)
		if emptyErr != nil {
			return emptyErr
		}
		if !empty {
			return initRepoInExistingDir(ctx, repoDir, auth.URL, cleanURL, ref, commitSHA, env, out)
		}

		args := []string{"clone", "--depth=1"}
		if ref != "HEAD" {
			args = append(args, "-b", ref)
		}
		args = append(args, auth.URL, repoDir)
		if err := runGit(ctx, "", args, env, out); err != nil {
			return err
		}
		// Defensive: never keep credentials in origin, even if a future git
		// version rewrites the URL.
		if err := runGit(ctx, repoDir, []string{"remote", "set-url", "origin", cleanURL}, env, out); err != nil {
			return err
		}
		if commitSHA != "" {
			if err := runGit(ctx, repoDir, []string{"checkout", "-f", "-q", commitSHA}, env, out); err != nil {
				if err := runGit(ctx, repoDir, []string{"fetch", "--depth=1", "origin", commitSHA}, env, out); err != nil {
					return err
				}
				return runGit(ctx, repoDir, []string{"checkout", "-f", "-q", commitSHA}, env, out)
			}
		}
		return nil
	}

	// Existing checkout: drop any stale token from origin first, then fetch
	// with a fresh token from the environment.
	if err := runGit(ctx, repoDir, []string{"remote", "set-url", "origin", cleanURL}, env, out); err != nil {
		return err
	}

	if commitSHA != "" {
		if err := runGit(ctx, repoDir, []string{"fetch", "--depth=1", auth.URL, ref}, env, out); err == nil {
			if err := runGit(ctx, repoDir, []string{"checkout", "-f", "-q", commitSHA}, env, out); err == nil {
				return nil
			}
		}
		if err := runGit(ctx, repoDir, []string{"fetch", "--depth=1", auth.URL, commitSHA}, env, out); err != nil {
			return err
		}
		return runGit(ctx, repoDir, []string{"checkout", "-f", "-q", commitSHA}, env, out)
	}

	if ref == "HEAD" {
		if err := runGit(ctx, repoDir, []string{"fetch", "--depth=1", auth.URL}, env, out); err != nil {
			return err
		}
		return runGit(ctx, repoDir, []string{"checkout", "-f", "-q", "FETCH_HEAD"}, env, out)
	}

	if err := runGit(ctx, repoDir, []string{"fetch", "--depth=1", auth.URL, ref}, env, out); err != nil {
		return err
	}
	return runGit(ctx, repoDir, []string{"checkout", "-f", "-q", "FETCH_HEAD"}, env, out)
}

// dirIsEmpty reports whether path is missing or has no entries.
func dirIsEmpty(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read repo directory: %w", err)
	}
	return len(entries) == 0, nil
}

// initRepoInExistingDir prepares a checkout in a directory that already has
// untracked files, such as a .env created before the first deploy. The
// checkout overwrites tracked files but leaves untracked files in place.
func initRepoInExistingDir(ctx context.Context, repoDir, fetchURL, cleanURL, ref, commitSHA string, env []string, out io.Writer) error {
	if err := runGit(ctx, "", []string{"init", "-q", repoDir}, env, out); err != nil {
		return fmt.Errorf("git init: %w", err)
	}

	switch {
	case commitSHA != "":
		if err := runGit(ctx, repoDir, []string{"fetch", "--depth=1", fetchURL, commitSHA}, env, out); err != nil {
			return err
		}
		if err := runGit(ctx, repoDir, []string{"checkout", "-f", "-q", commitSHA}, env, out); err != nil {
			return err
		}
	case ref == "HEAD":
		if err := runGit(ctx, repoDir, []string{"fetch", "--depth=1", fetchURL}, env, out); err != nil {
			return err
		}
		if err := runGit(ctx, repoDir, []string{"checkout", "-f", "-q", "FETCH_HEAD"}, env, out); err != nil {
			return err
		}
	default:
		if err := runGit(ctx, repoDir, []string{"fetch", "--depth=1", fetchURL, ref}, env, out); err != nil {
			return err
		}
		if err := runGit(ctx, repoDir, []string{"checkout", "-f", "-q", "FETCH_HEAD"}, env, out); err != nil {
			return err
		}
	}

	return runGit(ctx, repoDir, []string{"remote", "add", "origin", cleanURL}, env, out)
}

// runGit executes git with the supplied environment and a redacting writer.
func runGit(ctx context.Context, dir string, args, env []string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	prepareCommand(cmd)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

// sanitizeRepoURL removes embedded credentials and normalizes GitHub SSH URLs
// to HTTPS so the installation token can be used. It reports whether the host
// is github.com.
func sanitizeRepoURL(raw string) (string, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false, fmt.Errorf("repository is required")
	}

	if strings.HasPrefix(raw, "git@github.com:") {
		path := strings.TrimPrefix(raw, "git@github.com:")
		path = strings.TrimSuffix(path, ".git")
		return "https://github.com/" + strings.TrimSuffix(path, "/") + ".git", true, nil
	}
	if strings.HasPrefix(raw, "git@") {
		return raw, false, nil
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false, fmt.Errorf("invalid repository URL")
	}
	isGitHub := strings.EqualFold(u.Hostname(), "github.com")
	u.User = nil
	return u.String(), isGitHub, nil
}

var (
	urlCredentialPattern = regexp.MustCompile(`(?i)(https?://)[^@\s/]+@`)
	// token patterns seen in git errors and old config files
	headerPattern = regexp.MustCompile(`(?i)(Authorization:\s*(?:Basic|Bearer)\s+)[A-Za-z0-9+/=._-]+`)
	tokenPattern  = regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9_]{20,}|x-access-token:)[^\s@]+`)
)

// redactingWriter strips tokens and credential URLs from git output before it
// reaches the job log stream. Chunks are handled as they arrive; git emits
// errors line by line, so the token never spans a write in practice.
type redactingWriter struct {
	w      io.Writer
	secret string
}

func newRedactingWriter(w io.Writer, token string) io.Writer {
	return &redactingWriter{w: w, secret: token}
}

func (r *redactingWriter) Write(p []byte) (int, error) {
	s := string(p)
	if r.secret != "" {
		s = strings.ReplaceAll(s, r.secret, "[REDACTED]")
	}
	s = scrubLogLine(s)
	_, err := io.WriteString(r.w, s)
	return len(p), err
}

// scrubLogLine removes credential URLs and common token shapes from any line
// that reaches the job log stream. It is safe to apply more than once.
func scrubLogLine(line string) string {
	line = urlCredentialPattern.ReplaceAllString(line, "${1}[REDACTED]@")
	line = headerPattern.ReplaceAllString(line, "${1}[REDACTED]")
	line = tokenPattern.ReplaceAllString(line, "[REDACTED]")
	return line
}
