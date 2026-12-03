package jobengine

import (
	"strings"
	"testing"
)

func TestDefaultServerConfig(t *testing.T) {
	cfg := defaultServerConfig("/etc/ekilie/ssl/default.crt", "/etc/ekilie/ssl/default.key", true)

	for _, want := range []string{
		"listen 80 default_server;",
		"listen [::]:80 default_server;",
		"listen 443 ssl http2 default_server;",
		"listen [::]:443 ssl http2 default_server;",
		"server_name _;",
		"root /var/www/ekilie/default;",
		"error_page 404 /index.html;",
		`add_header X-Robots-Tag "noindex" always;`,
		"ssl_certificate /etc/ekilie/ssl/default.crt;",
		"ssl_certificate_key /etc/ekilie/ssl/default.key;",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("default server config missing %q", want)
		}
	}

	// Unknown paths must return the 404 status, not a friendly 200 that search
	// engines would index across every domain pointing at the instance.
	if strings.Contains(cfg, "try_files") {
		t.Error("default server config must not fall back to a 200 response")
	}
}

func TestDefaultServerConfigWithoutTLS(t *testing.T) {
	cfg := defaultServerConfig("/etc/ekilie/ssl/default.crt", "/etc/ekilie/ssl/default.key", false)

	if strings.Contains(cfg, "listen 443") {
		t.Error("TLS-less config must not listen on 443")
	}
	if strings.Contains(cfg, "ssl_certificate") {
		t.Error("TLS-less config must not reference certificate paths")
	}
	if !strings.Contains(cfg, "server_name _;") {
		t.Error("catch-all must answer every hostname")
	}
}

func TestDefaultPageEmbedded(t *testing.T) {
	page := string(defaultPageHTML)
	if len(page) < 1000 {
		t.Fatalf("embedded page looks truncated (%d bytes)", len(page))
	}
	for _, want := range []string{
		"Ekilie Cloud",
		`name="robots" content="noindex, nofollow"`,
		"ekilie.cloud",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("embedded page missing %q", want)
		}
	}
	// The page is served by machines that may have no outbound access, so it
	// must be self-contained.
	for _, forbidden := range []string{`<script src=`, `<link rel="stylesheet"`} {
		if strings.Contains(page, forbidden) {
			t.Errorf("embedded page must not load external assets (%q)", forbidden)
		}
	}
}
