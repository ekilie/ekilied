package jobengine

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// nginxSitesAvailable holds one config file per site.
	nginxSitesAvailable = "/etc/nginx/sites-available"
	// supervisorConfDir holds one program config per site daemon.
	supervisorConfDir = "/etc/supervisor/conf.d"
)

// sitesRoot is where every site directory lives. Nothing site-scoped may
// resolve outside it. It is a variable so tests can point it at a temp dir.
var sitesRoot = "/opt/ekilie/sites"

// validSiteName matches lowercase alphanumeric names with dashes, starting
// with an alphanumeric, up to 63 characters. It is the only shape allowed to
// reach filesystem paths, nginx config filenames, and supervisor program
// names.
var validSiteName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// validDaemonName matches supervisor program name segments: the site name
// alphabet plus underscores.
var validDaemonName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// validDomain matches a lowercase DNS name. Certbot args are passed without a
// shell, but validating first keeps stray values out of certificate paths and
// nginx config.
var validDomain = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// siteScopedActions operate on a site directory and require a valid site_name.
var siteScopedActions = map[string]bool{
	"site_create":       true,
	"site_delete":       true,
	"site_sync":         true,
	"command":           true,
	"deploy":            true,
	"read_env":          true,
	"write_env":         true,
	"update_env":        true,
	"site_raw_nginx":    true,
	"read_nginx_config": true,
	"daemon_create":     true,
	"daemon_delete":     true,
	"daemon_restart":    true,
}

// daemonActions additionally require a valid daemon name.
var daemonActions = map[string]bool{
	"daemon_create":  true,
	"daemon_delete":  true,
	"daemon_restart": true,
}

// validateSiteName rejects any name that could escape the site root when
// interpolated into a path, a config filename, or a supervisor program name.
func validateSiteName(siteName string) error {
	if !validSiteName.MatchString(siteName) {
		return fmt.Errorf("invalid site name %q: must match %s", siteName, validSiteName.String())
	}
	return nil
}

// validateDaemonName rejects daemon names that could escape the supervisor
// config directory or inject supervisorctl arguments.
func validateDaemonName(name string) error {
	if !validDaemonName.MatchString(name) {
		return fmt.Errorf("invalid daemon name %q: must match %s", name, validDaemonName.String())
	}
	return nil
}

// validateDomain rejects values that are not plain lowercase DNS names.
func validateDomain(domain string) error {
	if len(domain) == 0 || len(domain) > 253 || !validDomain.MatchString(domain) {
		return fmt.Errorf("invalid domain %q", domain)
	}
	return nil
}

// validateActionParams rejects job params that would reach filesystem paths,
// nginx config filenames, or supervisor program names before any work starts.
// Path builders validate again defensively.
func validateActionParams(action string, params map[string]any) error {
	if siteScopedActions[action] {
		siteName, _ := params["site_name"].(string)
		if err := validateSiteName(siteName); err != nil {
			return err
		}
	}
	if daemonActions[action] {
		name, _ := params["name"].(string)
		if err := validateDaemonName(name); err != nil {
			return err
		}
	}
	switch action {
	case "ssh_key_sync":
		_, keys, err := parseSSHKeySyncParams(params)
		if err != nil {
			return err
		}
		if _, err := normalizeSSHKeyList(keys); err != nil {
			return err
		}
	case "ssh_key_add", "ssh_key_remove":
		publicKey, _ := params["public_key"].(string)
		if _, err := normalizeSSHPublicKey(publicKey); err != nil {
			return err
		}
	case "sshnitch_configure":
		if _, err := parseSSHNitchConfigParams(params); err != nil {
			return err
		}
	case "system_dns_repair":
		if value, ok := params["force"]; ok {
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("force must be a boolean")
			}
		}
		for _, host := range stringSliceParam(params["check_hosts"]) {
			if err := validateDomain(strings.ToLower(host)); err != nil {
				return err
			}
		}
	}
	return nil
}

// isContained reports whether target stays inside root after cleaning.
func isContained(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// siteDirPath returns the site directory, guaranteed to live inside sitesRoot.
func siteDirPath(siteName string) (string, error) {
	if err := validateSiteName(siteName); err != nil {
		return "", err
	}
	dir := filepath.Join(sitesRoot, siteName)
	if !isContained(sitesRoot, dir) {
		return "", fmt.Errorf("site path %q escapes %s", dir, sitesRoot)
	}
	return dir, nil
}

// siteRepoPath returns the checkout directory for a site.
func siteRepoPath(siteName string) (string, error) {
	dir, err := siteDirPath(siteName)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "current"), nil
}

// staticRootPath resolves a static site's publish directory inside current/.
// Publish dirs are always relative (dist, build, .output/public). Absolute
// paths and parent traversal are rejected so nginx can never be pointed
// outside the site checkout.
func staticRootPath(siteName, publishDir string) (string, error) {
	repoDir, err := siteRepoPath(siteName)
	if err != nil {
		return "", err
	}
	publishDir = strings.TrimSpace(publishDir)
	if filepath.IsAbs(publishDir) {
		return "", fmt.Errorf("invalid publish dir %q: must be relative to current", publishDir)
	}
	publishDir = strings.TrimPrefix(publishDir, "./")
	publishDir = strings.Trim(publishDir, "/")
	if publishDir == "" {
		publishDir = "dist"
	}
	clean := filepath.Clean(publishDir)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid publish dir %q: must stay inside current", publishDir)
	}
	root := filepath.Join(repoDir, clean)
	if !isContained(repoDir, root) {
		return "", fmt.Errorf("publish dir %q escapes %s", publishDir, repoDir)
	}
	return root, nil
}
