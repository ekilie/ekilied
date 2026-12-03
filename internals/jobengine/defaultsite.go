package jobengine

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// defaultPageHTML is the branded page served for hostnames that no site on
// this instance claims. It ships inside the daemon binary so a BYO server with
// no outbound access still gets the page.
//
//go:embed defaultpage.html
var defaultPageHTML []byte

const (
	// defaultPageDir holds the catch-all page.
	defaultPageDir = "/var/www/ekilie/default"
	// defaultSSLDir holds the self-signed certificate for the catch-all.
	defaultSSLDir = "/etc/ekilie/ssl"
	// defaultVhostName is deliberately prefixed so it sorts first in
	// sites-enabled. The explicit default_server flag is what actually makes
	// nginx pick it; the name only keeps behavior stable if that flag is ever
	// dropped by accident.
	defaultVhostName = "000-ekilie-default"
)

// defaultCertificatePaths returns the self-signed certificate used by the
// catch-all TLS server.
func defaultCertificatePaths() (certPath, keyPath string) {
	return filepath.Join(defaultSSLDir, "default.crt"), filepath.Join(defaultSSLDir, "default.key")
}

// defaultServerConfig builds the catch-all vhost. It answers every request
// whose Host or SNI does not match a site, with the branded page and a 404.
// withTLS is false only when the self-signed certificate could not be
// generated; in that case the 443 server is omitted rather than pointing at a
// missing certificate, which would make nginx refuse to start.
func defaultServerConfig(certPath, keyPath string, withTLS bool) string {
	var b strings.Builder
	b.WriteString(`# Managed by ekilied: catch-all for hostnames without a site.
# Never remove: without an explicit default_server nginx serves the first
# loaded site for any unknown Host, which leaks one site on another domain.
server {
    listen 80 default_server;
    listen [::]:80 default_server;
    server_name _;

    root /var/www/ekilie/default;

    location = /index.html {
        internal;
    }

    location / {
        return 404;
    }

    error_page 404 /index.html;
    add_header X-Robots-Tag "noindex" always;
}
`)
	if withTLS {
		fmt.Fprintf(&b, `
server {
    listen 443 ssl http2 default_server;
    listen [::]:443 ssl http2 default_server;
    server_name _;

    ssl_certificate %s;
    ssl_certificate_key %s;
    ssl_protocols TLSv1.2 TLSv1.3;

    root /var/www/ekilie/default;

    location = /index.html {
        internal;
    }

    location / {
        return 404;
    }

    error_page 404 /index.html;
    add_header X-Robots-Tag "noindex" always;
}
`, certPath, keyPath)
	}
	return b.String()
}

// generateDefaultCertificate creates the self-signed certificate used by the
// catch-all TLS server. Browsers warn for it, which is acceptable: the goal is
// to answer unconfigured hosts without a valid certificate for their name,
// not to look trustworthy for domains we do not serve.
func generateDefaultCertificate(ctx context.Context, certPath, keyPath string) error {
	if err := os.MkdirAll(filepath.Dir(certPath), 0755); err != nil {
		return fmt.Errorf("create certificate dir: %w", err)
	}
	out, err := exec.CommandContext(ctx, "openssl",
		"req", "-x509", "-newkey", "rsa:2048", "-sha256", "-nodes",
		"-days", "3650",
		"-subj", "/CN=ekilie.cloud",
		"-keyout", keyPath,
		"-out", certPath,
	).CombinedOutput()
	if err != nil {
		return fmt.Errorf("openssl: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(keyPath, 0600); err != nil {
		return fmt.Errorf("chmod default key: %w", err)
	}
	return nil
}

// ensureDefaultServer installs (or refreshes) the catch-all vhost so requests
// for unknown hostnames never fall through to a site. It is idempotent and
// conservative: if the generated config fails validation (for example an
// operator already owns a default_server), the catch-all is removed again and
// nginx is left exactly as it was, so the daemon can never break a working
// installation.
func ensureDefaultServer(ctx context.Context, out io.Writer) error {
	if _, err := exec.LookPath("nginx"); err != nil {
		// nginx is installed on demand; the hook in writeNginxConfig retries
		// once it exists.
		return nil
	}

	pagePath := filepath.Join(defaultPageDir, "index.html")
	pageChanged := true
	if current, err := os.ReadFile(pagePath); err == nil && string(current) == string(defaultPageHTML) {
		pageChanged = false
	}
	if pageChanged {
		if err := writeFileAtomic(pagePath, defaultPageHTML, 0644); err != nil {
			return fmt.Errorf("write default page: %w", err)
		}
	}

	certPath, keyPath := defaultCertificatePaths()
	withTLS := true
	if _, err := os.Stat(certPath); err != nil {
		if err := generateDefaultCertificate(ctx, certPath, keyPath); err != nil {
			fmt.Fprintf(out, "[default] self-signed certificate unavailable: %v\n", err)
			withTLS = false
		}
	}

	path, err := nginxConfigPath(defaultVhostName)
	if err != nil {
		return err
	}
	cfg := defaultServerConfig(certPath, keyPath, withTLS)
	symlink := filepath.Join(nginxSitesEnabled, defaultVhostName)

	changed := pageChanged
	if current, err := os.ReadFile(path); err != nil || string(current) != cfg {
		changed = true
	}
	linkOK := false
	if target, err := os.Readlink(symlink); err == nil && target == path {
		linkOK = true
	}
	if !changed && linkOK {
		return nil
	}

	if err := writeFileAtomic(path, []byte(cfg), 0644); err != nil {
		return fmt.Errorf("write default vhost: %w", err)
	}
	_ = os.Remove(symlink)
	if err := os.Symlink(path, symlink); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("enable default vhost: %w", err)
	}

	if testOut, err := exec.CommandContext(ctx, "nginx", "-t").CombinedOutput(); err != nil {
		// Never leave a catch-all that stops nginx from reloading. The most
		// likely cause is an operator-managed default_server already present.
		_ = os.Remove(path)
		_ = os.Remove(symlink)
		_ = exec.Command("systemctl", "reload-or-restart", "nginx").Run()
		return fmt.Errorf("nginx validation failed for the default vhost: %s", strings.TrimSpace(string(testOut)))
	}
	exec.CommandContext(ctx, "systemctl", "enable", "nginx").Run()
	if err := run(ctx, out, "systemctl", "reload-or-restart", "nginx"); err != nil {
		_ = os.Remove(path)
		_ = os.Remove(symlink)
		_ = exec.Command("systemctl", "reload-or-restart", "nginx").Run()
		return fmt.Errorf("reload nginx: %w", err)
	}
	fmt.Fprintf(out, "[default] installed the catch-all page for unconfigured hosts\n")
	return nil
}

// EnsureDefaultServer is the startup entry point used by the daemon. It is
// best effort: a failure is logged by the caller and must not stop the daemon,
// because site vhosts still get written and the previous nginx state remains
// valid.
func EnsureDefaultServer(ctx context.Context, out io.Writer) error {
	return ensureDefaultServer(ctx, out)
}

// ensureDefaultServerIfMissing keeps the catch-all invariant when nginx is
// installed after the daemon started (or when the file was removed). It is
// called before a site vhost is written; a failure is reported in the job log
// but never blocks site configuration.
func ensureDefaultServerIfMissing(ctx context.Context, out io.Writer) {
	path, err := nginxConfigPath(defaultVhostName)
	if err == nil {
		if _, statErr := os.Stat(path); statErr == nil {
			return
		}
	}
	if err := ensureDefaultServer(ctx, out); err != nil {
		fmt.Fprintf(out, "[default] catch-all vhost: %v\n", err)
	}
}
