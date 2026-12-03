package jobengine

import (
	"os"
	"sort"
)

// CertificateDomains lists the Let's Encrypt lineages present on the host. The
// control plane uses this to mark certificate records missing when a lineage
// disappears from disk. The result is always a non-nil slice so "no
// certificates" is distinguishable from "not reported".
func CertificateDomains() []string {
	return certificateDomainsIn(letsencryptLive)
}

// certificateDomainsIn is CertificateDomains for a specific directory, so tests
// can use a temporary path.
func certificateDomainsIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	domains := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		domains = append(domains, entry.Name())
	}
	sort.Strings(domains)
	return domains
}
