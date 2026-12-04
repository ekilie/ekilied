package jobengine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// defaultSitePort mirrors siteVhostConfig: a site with no recorded port is
// proxied to 3000.
const defaultSitePort = 3000

// toolchainDirs are common install locations that provisioning writes but the
// daemon's systemd PATH does not include. Go lands in /usr/local/go and is only
// exported through /etc/profile.d, which services never source; rustup installs
// into the root cargo directory. Only directories that exist are added, so a
// server without a toolchain is unaffected.
var toolchainDirs = []string{
	"/usr/local/go/bin",
	"/usr/local/cargo/bin",
	"/root/.cargo/bin",
}

// augmentPathValue appends existing toolchain directories that are missing from
// a PATH value, preserving the existing order and never duplicating an entry.
func augmentPathValue(value string, dirs []string, exists func(string) bool) string {
	parts := make([]string, 0, len(dirs)+1)
	if value != "" {
		parts = strings.Split(value, ":")
	}
	for _, dir := range dirs {
		if !exists(dir) {
			continue
		}
		seen := false
		for _, part := range parts {
			if part == dir {
				seen = true
				break
			}
		}
		if !seen {
			parts = append(parts, dir)
		}
	}
	return strings.Join(parts, ":")
}

// augmentEnvPath applies augmentPathValue to the PATH entry of an environment
// slice. A missing PATH entry is appended.
func augmentEnvPath(env []string) []string {
	return augmentEnvPathWith(env, toolchainDirs, dirExists)
}

// augmentEnvPathWith is augmentEnvPath with injectable dirs and existence check.
func augmentEnvPathWith(env []string, dirs []string, exists func(string) bool) []string {
	pathIndex := -1
	pathValue := ""
	for i, entry := range env {
		if strings.HasPrefix(entry, "PATH=") {
			pathIndex = i
			pathValue = strings.TrimPrefix(entry, "PATH=")
			break
		}
	}

	augmented := augmentPathValue(pathValue, dirs, exists)
	if augmented == pathValue {
		return env
	}
	if pathIndex >= 0 {
		env[pathIndex] = "PATH=" + augmented
		return env
	}
	return append(env, "PATH="+augmented)
}

// parseEnvContent reads KEY=value lines. Blank lines and comments are skipped, a
// leading "export " is ignored, and matching quotes around a value are removed.
// This is the daemon side of the .env contract: whatever an app would read with
// a dotenv loader is what gets injected into site processes.
func parseEnvContent(content string) map[string]string {
	env := make(map[string]string)
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))

		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') ||
				(value[0] == '\'' && value[len(value)-1] == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		env[key] = value
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

// siteHomeDir returns the HOME for a site's processes. It lives under the site
// directory so build caches (Go, npm) survive deploys and never land inside the
// git checkout.
func siteHomeDir(siteName string) (string, error) {
	dir, err := siteDirPath(siteName)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ".home"), nil
}

// ensureSiteHome creates the site HOME directory if needed.
func ensureSiteHome(home string) error {
	if err := os.MkdirAll(home, 0755); err != nil {
		return fmt.Errorf("create site HOME: %w", err)
	}
	return nil
}

// sitePort resolves the port the vhost proxies to. The control plane value
// wins; a PORT in the .env file is the fallback for jobs that predate the param.
func sitePort(params map[string]any, fileEnv map[string]string) int {
	switch v := params["port"].(type) {
	case float64:
		if v > 0 {
			return int(v)
		}
	case int:
		if v > 0 {
			return v
		}
	}
	if v, err := strconv.Atoi(strings.TrimSpace(fileEnv["PORT"])); err == nil && v > 0 {
		return v
	}
	return defaultSitePort
}

// mergeRuntimeEnv builds the environment for a site process. The daemon
// environment comes first, the site .env second, and platform variables last,
// so platform values always win. Entries are sorted for deterministic behavior.
func mergeRuntimeEnv(base []string, fileEnv, platform map[string]string) []string {
	merged := make(map[string]string, len(base)+len(fileEnv)+len(platform))
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		merged[key] = value
	}
	for key, value := range fileEnv {
		merged[key] = value
	}
	for key, value := range platform {
		merged[key] = value
	}

	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+merged[key])
	}
	return out
}

// siteBuildCacheEnv returns per-site cache locations as defaults. Keys already
// present in the daemon environment or the site .env are left alone so a
// project can point a cache somewhere else.
func siteBuildCacheEnv(home string, fileEnv map[string]string) map[string]string {
	cache := filepath.Join(home, ".cache")
	defaults := map[string]string{
		"XDG_CACHE_HOME":   cache,
		"GOCACHE":          filepath.Join(cache, "go-build"),
		"GOPATH":           filepath.Join(home, "go"),
		"npm_config_cache": filepath.Join(home, ".npm"),
	}
	out := make(map[string]string, len(defaults))
	for key, value := range defaults {
		if os.Getenv(key) != "" || fileEnv[key] != "" {
			continue
		}
		out[key] = value
	}
	return out
}

// siteRuntimeEnv is the environment for deploy scripts and commands: the daemon
// environment plus the site .env plus PORT, SITE_NAME, HOME and per-site build
// caches. Values are never logged; only the process receives them.
func siteRuntimeEnv(siteName string, params map[string]any) []string {
	content, _ := readEnvFile(siteName, params)
	fileEnv := parseEnvContent(content)

	platform := map[string]string{
		"SITE_NAME": siteName,
		"PORT":      strconv.Itoa(sitePort(params, fileEnv)),
		// Deploys get a per-site HOME for build caches, so PM2_HOME must be
		// pinned to the daemon's value. Otherwise pm2 starts a separate
		// daemon per site and nothing is restored after a reboot.
		"PM2_HOME": pm2Home(),
	}
	if home, err := siteHomeDir(siteName); err == nil {
		if mkErr := ensureSiteHome(home); mkErr == nil {
			platform["HOME"] = home
			for key, value := range siteBuildCacheEnv(home, fileEnv) {
				platform[key] = value
			}
		}
	}
	return augmentEnvPath(mergeRuntimeEnv(os.Environ(), fileEnv, platform))
}

// workerRuntimeEnv is the environment handed to a supervisor worker: the site
// .env, optional job-level env, then platform variables. HOME is owned by the
// unprivileged worker user so package caches keep working.
func workerRuntimeEnv(siteName string, params map[string]any) map[string]string {
	content, _ := readEnvFile(siteName, params)
	env := parseEnvContent(content)
	if env == nil {
		env = make(map[string]string)
	}
	if jobEnv, ok := params["env"].(map[string]any); ok {
		for key, value := range jobEnv {
			env[key] = fmt.Sprintf("%v", value)
		}
	}

	port := sitePort(params, env)
	if home, err := siteHomeDir(siteName); err == nil {
		if mkErr := ensureSiteHome(home); mkErr == nil {
			_ = exec.Command("chown", "ekilie:ekilie", home).Run()
			env["HOME"] = home
		}
	}
	env["SITE_NAME"] = siteName
	env["PORT"] = strconv.Itoa(port)
	env["PATH"] = augmentPathValue(os.Getenv("PATH"), toolchainDirs, dirExists)
	return env
}

// workerEnvironmentSection renders supervisor's environment= line. An empty map
// produces an empty string so the generated config stays valid.
func workerEnvironmentSection(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", key, env[key]))
	}
	return fmt.Sprintf("environment=%s\n", strings.Join(parts, ","))
}
