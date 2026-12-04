// Package dnsrepair checks system name resolution and repairs broken resolver
// configuration. Repairs are serialized, preserve working custom DNS, and roll
// back if the new configuration does not fix resolution.
package dnsrepair

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// confPath is the persistent systemd-resolved drop-in.
	confPath = "/etc/systemd/resolved.conf.d/99-ekilie-dns.conf"
	// probeHost is the public name used to test a resolver.
	probeHost = "github.com"
	// defaultTimeout bounds one host lookup during health checks.
	defaultTimeout = 5 * time.Second
)

var candidates = []string{"1.1.1.1", "8.8.8.8", "9.9.9.9"}
var fallbacks = []string{"149.112.112.112", "8.8.4.4"}

var (
	lookupHost = func(ctx context.Context, host string) ([]string, error) {
		return net.DefaultResolver.LookupHost(ctx, host)
	}
	probeResolver = probeViaNetwork
	runCommand    = runCommandWithTimeout
	readFile      = os.ReadFile
	writeFile     = writeFileAtomic
	removeFile    = os.Remove
	defaultIface  = detectDefaultInterface
	now           = time.Now
	repairMu      sync.Mutex
)

// Health is the DNS state included in heartbeats and job results.
type Health struct {
	OK        bool      `json:"dns_ok"`
	Resolvers []string  `json:"dns_resolvers,omitempty"`
	CheckedAt time.Time `json:"dns_checked_at,omitempty"`
	Error     string    `json:"dns_error,omitempty"`
	LatencyMS int64     `json:"dns_latency_ms,omitempty"`
}

// Result reports what a repair did and the resulting health.
type Result struct {
	Health
	Applied           bool             `json:"applied"`
	Changed           bool             `json:"changed"`
	Reason            string           `json:"reason,omitempty"`
	ResolverLatencyMS map[string]int64 `json:"resolver_latency_ms,omitempty"`
}

// DefaultHosts returns the standard DNS health probes for the daemon: GitHub
// plus the control plane hostname when it can be parsed.
func DefaultHosts(apiURL string) []string {
	hosts := []string{probeHost}
	if u, err := url.Parse(strings.TrimSpace(apiURL)); err == nil {
		if host := u.Hostname(); host != "" {
			hosts = append(hosts, host)
		}
	}
	return uniqueStrings(hosts)
}

// Check resolves every host through the system resolver and returns the
// current resolver list. The first failure is reported.
func Check(ctx context.Context, hosts []string, timeout time.Duration) Health {
	started := now()
	health := Health{CheckedAt: started.UTC(), Resolvers: currentResolvers(ctx)}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	hosts = normalizeHosts(hosts)
	for _, host := range hosts {
		lookupCtx, cancel := context.WithTimeout(ctx, timeout)
		addrs, err := lookupHost(lookupCtx, host)
		cancel()
		if err != nil {
			health.Error = fmt.Sprintf("%s: %v", host, err)
			return health
		}
		if len(addrs) == 0 {
			health.Error = fmt.Sprintf("%s: no addresses", host)
			return health
		}
	}
	health.OK = true
	health.LatencyMS = now().Sub(started).Milliseconds()
	return health
}

// Repair checks resolution first. A healthy system is left untouched unless
// force is set. If the public resolvers are unreachable, the existing
// configuration is preserved. A failed post-repair check restores the old
// configuration so a working custom DNS setup is never lost.
func Repair(ctx context.Context, force bool, hosts []string) (Result, error) {
	repairMu.Lock()
	defer repairMu.Unlock()

	hosts = normalizeHosts(hosts)
	before := Check(ctx, hosts, defaultTimeout)
	if before.OK && !force {
		return Result{Health: before, Reason: "dns healthy; current configuration preserved"}, nil
	}

	iface := defaultIface()
	if iface == "" {
		return Result{Health: before}, errors.New("no default route; cannot apply per-link DNS")
	}

	working := make([]string, 0, len(candidates))
	latency := make(map[string]int64, len(candidates))
	for _, resolver := range candidates {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		took, err := probeResolver(probeCtx, resolver, probeHost)
		cancel()
		if err != nil {
			log.Printf("[dns] resolver %s did not answer: %v", resolver, err)
			continue
		}
		working = append(working, resolver)
		latency[resolver] = took.Milliseconds()
	}
	if len(working) == 0 {
		return Result{
			Health: before,
			Reason: "public resolvers unreachable; current configuration preserved",
		}, errors.New("no public DNS resolver answered; keeping current configuration")
	}

	oldConfig, readErr := readFile(confPath)
	oldExists := readErr == nil
	if readErr != nil && !os.IsNotExist(readErr) {
		return Result{Health: before}, fmt.Errorf("read current DNS config: %w", readErr)
	}

	desired := buildConfig(working)
	changed := !oldExists || string(oldConfig) != desired
	if changed {
		if err := writeFile(confPath, []byte(desired), 0644); err != nil {
			return Result{Health: before}, fmt.Errorf("write DNS config: %w", err)
		}
	}

	if err := apply(ctx, iface, working); err != nil {
		restoreConfig(oldConfig, oldExists)
		_, _ = runCommand(ctx, "systemctl", "restart", "systemd-resolved")
		_, _ = runCommand(ctx, "resolvectl", "revert", iface)
		return Result{Health: before, Changed: changed}, fmt.Errorf("apply DNS config: %w", err)
	}

	after := Check(ctx, hosts, defaultTimeout)
	result := Result{
		Health:            after,
		Applied:           true,
		Changed:           changed,
		ResolverLatencyMS: latency,
	}
	if len(working) < len(candidates) {
		result.Reason = "using reachable resolver subset: " + strings.Join(working, " ")
	}
	if after.OK {
		log.Printf("[dns] repaired; resolvers=%s latency=%dms", strings.Join(working, " "), after.LatencyMS)
		return result, nil
	}

	// The new configuration did not fix resolution. Put the previous state
	// back rather than leaving a system that may have been working differently.
	restoreConfig(oldConfig, oldExists)
	_, _ = runCommand(ctx, "systemctl", "restart", "systemd-resolved")
	_, _ = runCommand(ctx, "resolvectl", "revert", iface)
	restored := Check(ctx, hosts, defaultTimeout)
	result.Health = restored
	result.Applied = false
	result.Reason = "repair did not restore resolution; previous configuration restored"
	return result, fmt.Errorf("dns still unhealthy after repair: %s", after.Error)
}

func apply(ctx context.Context, iface string, resolvers []string) error {
	if _, err := runCommand(ctx, "systemctl", "restart", "systemd-resolved"); err != nil {
		return err
	}
	if _, err := runCommand(ctx, "resolvectl", "flush-caches"); err != nil {
		return err
	}
	args := append([]string{"dns", iface}, resolvers...)
	if _, err := runCommand(ctx, "resolvectl", args...); err != nil {
		return err
	}
	if _, err := runCommand(ctx, "resolvectl", "domain", iface, "~."); err != nil {
		return err
	}
	_, _ = runCommand(ctx, "resolvectl", "flush-caches")
	return nil
}

func buildConfig(resolvers []string) string {
	var b strings.Builder
	b.WriteString("[Resolve]\n")
	fmt.Fprintf(&b, "DNS=%s\n", strings.Join(resolvers, " "))
	fmt.Fprintf(&b, "FallbackDNS=%s\n", strings.Join(fallbacks, " "))
	return b.String()
}

func restoreConfig(old []byte, existed bool) {
	if existed {
		_ = writeFile(confPath, old, 0644)
		return
	}
	_ = removeFile(confPath)
}

func currentResolvers(ctx context.Context) []string {
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := runCommand(cmdCtx, "resolvectl", "dns")
	if err == nil {
		if resolvers := parseResolvectlDNS(out); len(resolvers) > 0 {
			return resolvers
		}
	}
	return resolvConfResolvers()
}

func parseResolvectlDNS(out string) []string {
	var resolvers []string
	for _, line := range strings.Split(out, "\n") {
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue
		}
		for _, field := range strings.Fields(line[idx+1:]) {
			if ip := net.ParseIP(field); ip != nil {
				resolvers = append(resolvers, ip.String())
			}
		}
	}
	return sortedUnique(resolvers)
}

func resolvConfResolvers() []string {
	data, err := readFile("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	var resolvers []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if ip := net.ParseIP(fields[1]); ip != nil && !ip.IsLoopback() {
				resolvers = append(resolvers, ip.String())
			}
		}
	}
	return sortedUnique(resolvers)
}

func probeViaNetwork(ctx context.Context, resolverIP, host string) (time.Duration, error) {
	started := now()
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, net.JoinHostPort(resolverIP, "53"))
		},
	}
	addrs, err := resolver.LookupHost(ctx, host)
	if err != nil {
		return 0, err
	}
	if len(addrs) == 0 {
		return 0, fmt.Errorf("no addresses")
	}
	return now().Sub(started), nil
}

func runCommandWithTimeout(ctx context.Context, name string, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, name, args...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text != "" {
			return text, fmt.Errorf("%s: %w (output: %s)", name, err, text)
		}
		return text, err
	}
	return text, nil
}

func detectDefaultInterface() string {
	out, err := runCommand(context.Background(), "ip", "route", "show", "default")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i, field := range fields {
			if field == "dev" && i+1 < len(fields) {
				return fields[i+1]
			}
		}
	}
	return ""
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ekilie-dns-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func normalizeHosts(hosts []string) []string {
	hosts = uniqueStrings(hosts)
	if len(hosts) == 0 {
		return []string{probeHost}
	}
	return hosts
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func sortedUnique(values []string) []string {
	values = uniqueStrings(values)
	sort.Strings(values)
	return values
}
