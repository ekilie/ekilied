package jobengine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ensureDeployVhost restores a site's nginx vhost when the config file or its
// enabled symlink is missing. Deploys carry the whole site config and run
// regularly, which makes them a reliable repair point after a package upgrade
// or manual cleanup removed routing.
func ensureDeployVhost(ctx context.Context, siteName string, params map[string]any, out io.Writer, logf func(string, ...any)) {
	domain, _ := params["domain"].(string)
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return
	}

	path, err := nginxConfigPath(siteName)
	if err != nil {
		return
	}
	symlink := filepath.Join(nginxSitesEnabled, siteName)
	if _, statErr := os.Stat(path); statErr == nil {
		if _, linkErr := os.Lstat(symlink); linkErr == nil {
			return
		}
	}

	logf("[deploy] nginx vhost for %s is missing, restoring it...", domain)
	if err := applySiteNginx(ctx, out, siteName, domain, params, hasCertificate(domain)); err != nil {
		logf("[deploy] warning: could not restore the nginx vhost: %v", err)
		return
	}
	logf("[deploy] nginx vhost restored for %s", domain)
}
