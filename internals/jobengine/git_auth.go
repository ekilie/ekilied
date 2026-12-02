package jobengine

import (
	"net/url"
	"os"
	"path/filepath"
)

// gitAuth prepares a GIT_ASKPASS helper for a private GitHub repository.
//
// The token is written to a 0600 file inside a 0700 temporary directory. The
// askpass script is 0700 and reads the token file. The token therefore does not
// appear in argv, the process environment, .git/config, or git output.
//
// Non-GitHub private hosts are not authenticated because the control plane's
// installation tokens are GitHub-scoped. Public URLs and SSH remotes still
// work. This limitation is documented in the README.
type gitAuth struct {
	URL     string
	Env     []string
	cleanup func()
}

func newGitAuth(cleanURL, token string, isGitHub bool) (*gitAuth, error) {
	auth := &gitAuth{URL: cleanURL, cleanup: func() {}}
	if token == "" || !isGitHub {
		return auth, nil
	}

	parsed, err := url.Parse(cleanURL)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != "https" {
		return auth, nil
	}
	parsed.User = url.User("x-access-token")

	dir, err := os.MkdirTemp("", "ekilied-git-auth-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		_ = os.RemoveAll(dir)
	}

	tokenPath := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenPath, []byte(token), 0600); err != nil {
		cleanup()
		return nil, err
	}
	if err := os.Chmod(tokenPath, 0600); err != nil {
		cleanup()
		return nil, err
	}

	scriptPath := filepath.Join(dir, "askpass.sh")
	script := "#!/bin/sh\ncat \"$(dirname \"$0\")/token\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0700); err != nil {
		cleanup()
		return nil, err
	}
	if err := os.Chmod(scriptPath, 0700); err != nil {
		cleanup()
		return nil, err
	}

	auth.URL = parsed.String()
	auth.Env = []string{
		"GIT_ASKPASS=" + scriptPath,
		"GIT_TERMINAL_PROMPT=0",
	}
	auth.cleanup = cleanup
	return auth, nil
}
