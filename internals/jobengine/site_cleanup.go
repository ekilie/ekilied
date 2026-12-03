package jobengine

import (
	"context"
	"os/exec"
	"strings"
)

// stopSiteProcess removes the site's PM2 process and persists the process list
// so a deleted site cannot be resurrected at the next boot. A missing pm2 or a
// missing process is not an error: site deletion must always proceed.
func stopSiteProcess(ctx context.Context, siteName string, logf func(string, ...any)) {
	if _, err := exec.LookPath("pm2"); err != nil {
		return
	}
	out, err := exec.CommandContext(ctx, "pm2", "delete", siteName).CombinedOutput()
	if err != nil {
		if !strings.Contains(string(out), "not found") {
			logf("[site] pm2 delete %s: %v", siteName, err)
		}
	} else {
		logf("[site] stopped PM2 process %s", siteName)
	}
	// Persist the process list so the removed process is not resurrected.
	_ = exec.CommandContext(ctx, "pm2", "save").Run()
}

// deleteSiteCertificates removes the Let's Encrypt lineages for a site's
// domains. A missing certbot, a missing lineage or an already-deleted
// certificate is tolerated; site deletion never depends on this.
func deleteSiteCertificates(ctx context.Context, domains []string, logf func(string, ...any)) {
	domains = validCertificateDomains(domains)
	if len(domains) == 0 {
		return
	}
	if _, err := exec.LookPath("certbot"); err != nil {
		logf("[site] certbot is not installed; certificate lineages were not removed")
		return
	}
	for _, domain := range domains {
		out, err := exec.CommandContext(ctx, "certbot",
			"delete", "--cert-name", domain, "--non-interactive",
		).CombinedOutput()
		if err != nil {
			if strings.Contains(string(out), "No certificate found with name") {
				continue
			}
			logf("[site] certbot delete %s: %v", domain, err)
			continue
		}
		logf("[site] removed certificate lineage %s", domain)
	}
}

// validCertificateDomains filters to domains the daemon accepts, lowercased,
// deduplicated and in input order. Domains become certbot arguments, so
// validation happens before anything reaches the command line.
func validCertificateDomains(domains []string) []string {
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, domain := range domains {
		domain = strings.ToLower(strings.TrimSpace(domain))
		if err := validateDomain(domain); err != nil {
			continue
		}
		if _, ok := seen[domain]; ok {
			continue
		}
		seen[domain] = struct{}{}
		out = append(out, domain)
	}
	return out
}
