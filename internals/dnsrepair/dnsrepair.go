// Package dnsrepair checks system name resolution and repairs broken resolver
// configuration. Repairs are serialized, preserve working custom DNS, and roll
// back if the new configuration does not fix resolution.
package dnsrepair

import (
	"context"
	"errors"
	"fmt"
	"github.com/ekilie/ekilied/pkg/logging"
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

var log = logging.For("dns")

const (
	// confPath is the persistent systemd-resolved drop-in.
	confPath = "/etc/systemd/resolved.conf.d/99-ekilie-dns.conf"
	// stubResolver is the systemd-resolved stub address.
	stubResolver = "127.0.0.53"
	// probeHost is the public name used to test a resolver.
	probeHost = "github.com"
	// defaultTimeout bounds one host lookup during health checks.
	defaultTimeout = 5 * time.Second
)

// resolvConfPath is a variable so tests can point the static fallback at a
// temporary file instead of the host resolver configuration.
var resolvConfPath = "/etc/resolv.conf"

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
	// applyStaticFallback is a test hook for the last-resort static resolv.conf.
	applyStaticFallback = applyStaticResolvConf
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

	// A wedged systemd-resolved stub is common after a host or storage
	// incident. Restart it and re-check before touching resolver config.
	if !before.OK && shouldRestartResolved(before.Error) {
		log.Warn("system resolver unhealthy; restarting systemd-resolved", "event", "dns_stub_unhealthy", "error", before.Error)
		if out, err := runCommand(ctx, "systemctl", "restart", "systemd-resolved"); err != nil {
			log.Error("systemd-resolved restart failed", "event", "dns_resolved_restart_failed", "error", err, "output", strings.TrimSpace(out))
		}
		_, _ = runCommand(ctx, "resolvectl", "flush-caches")
		recheck := Check(ctx, hosts, defaultTimeout)
		if recheck.OK {
			log.Info("resolution recovered after restarting systemd-resolved", "event", "dns_recovered", "path", "resolved_restart")
			return Result{Health: recheck, Applied: true, Reason: "restarted systemd-resolved; resolution recovered"}, nil
		}
		before = recheck
	}

	iface := defaultIface()
	if iface == "" {
		return Result{Health: before}, errors.New("no default route; cannot apply per-link DNS")
	}

	allCandidates := repairCandidates(ctx)
	log.Info("dns repair candidates", "event", "dns_repair_candidates", "candidates", strings.Join(allCandidates, " "))
	working := make([]string, 0, len(allCandidates))
	latency := make(map[string]int64, len(allCandidates))
	for _, resolver := range allCandidates {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		took, err := probeResolver(probeCtx, resolver, probeHost)
		cancel()
		if err != nil {
			log.Debug("resolver did not answer", "event", "dns_probe_failed", "resolver", resolver, "error", err)
			continue
		}
		working = append(working, resolver)
		latency[resolver] = took.Milliseconds()
	}
	if len(working) == 0 {
		return Result{
			Health: before,
			Reason: "no configured or public resolver answered; current configuration preserved",
		}, errors.New("no DNS resolver answered; keeping current configuration")
	}
	log.Info("dns working resolvers", "event", "dns_working_resolvers", "resolvers", strings.Join(working, " "))

	oldConfig, readErr := readFile(confPath)
	oldExists := readErr == nil
	if readErr != nil && !os.IsNotExist(readErr) {
		return Result{Health: before}, fmt.Errorf("read current DNS config: %w", readErr)
	}

	var applyErr error
	changed := false
	desired := buildConfig(working)
	if !oldExists || string(oldConfig) != desired {
		changed = true
		if err := writeFile(confPath, []byte(desired), 0644); err != nil {
			return Result{Health: before}, fmt.Errorf("write DNS config: %w", err)
		}
	}

	restoreApplied := func() {
		restoreConfig(oldConfig, oldExists)
		_, _ = runCommand(ctx, "systemctl", "restart", "systemd-resolved")
		_, _ = runCommand(ctx, "resolvectl", "revert", iface)
	}

	applyErr = apply(ctx, iface, working)
	if applyErr != nil {
		log.Warn("resolved apply failed", "event", "dns_apply_failed", "error", applyErr)
		restoreApplied()
	} else {
		after := Check(ctx, hosts, defaultTimeout)
		result := Result{
			Health:            after,
			Applied:           true,
			Changed:           changed,
			ResolverLatencyMS: latency,
		}
		if len(working) < len(allCandidates) {
			result.Reason = "using reachable resolver subset: " + strings.Join(working, " ")
		}
		if after.OK {
			log.Info("dns repaired via systemd-resolved", "event", "dns_repaired", "path", "resolved", "resolvers", strings.Join(working, " "), "latency_ms", after.LatencyMS)
			return result, nil
		}
		log.Warn("resolved config did not restore resolution; trying static resolv.conf", "event", "dns_resolved_verify_failed", "error", after.Error)
		restoreApplied()
	}

	// Last resort: systemd-resolved is wedged or its stub is unreachable.
	// Install a static resolv.conf so name resolution no longer depends on it.
	snapshot, err := snapshotResolvConf()
	if err != nil {
		log.Error("snapshot resolv.conf before static fallback failed", "event", "dns_static_snapshot_failed", "error", err)
		restored := Check(ctx, hosts, defaultTimeout)
		return Result{
			Health:  restored,
			Applied: false,
			Reason:  "repair failed; previous configuration restored",
		}, fmt.Errorf("dns still unhealthy after repair: %v", err)
	}
	restoreStatic := func() {
		restoreResolvConf(snapshot)
		_, _ = runCommand(ctx, "systemctl", "enable", "--now", "systemd-resolved")
	}
	if err := applyStaticFallback(ctx, working); err != nil {
		log.Error("static resolv.conf fallback failed", "event", "dns_static_fallback_failed", "error", err)
		restoreStatic()
		restored := Check(ctx, hosts, defaultTimeout)
		return Result{
			Health:  restored,
			Applied: false,
			Reason:  "repair failed; previous configuration restored",
		}, fmt.Errorf("dns still unhealthy after repair: %v", err)
	}
	after := Check(ctx, hosts, defaultTimeout)
	if after.OK {
		log.Info("dns repaired via static resolv.conf", "event", "dns_repaired", "path", "static", "resolvers", strings.Join(working, " "), "latency_ms", after.LatencyMS)
		return Result{
			Health:            after,
			Applied:           true,
			Changed:           true,
			Reason:            "systemd-resolved could not recover; static resolv.conf installed",
			ResolverLatencyMS: latency,
		}, nil
	}
	log.Warn("static resolv.conf did not restore resolution", "event", "dns_static_verify_failed", "error", after.Error)
	restoreStatic()
	restored := Check(ctx, hosts, defaultTimeout)
	return Result{
		Health:  restored,
		Applied: false,
		Reason:  "static fallback failed; previous configuration restored",
	}, fmt.Errorf("dns still unhealthy after static fallback: %s", after.Error)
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

// resolvConfSnapshot preserves the previous /etc/resolv.conf, including a
// symlink to the systemd-resolved stub, so the static fallback can roll back.
type resolvConfSnapshot struct {
	exists  bool
	symlink string
	data    []byte
	mode    os.FileMode
}

func snapshotResolvConf() (resolvConfSnapshot, error) {
	info, err := os.Lstat(resolvConfPath)
	if os.IsNotExist(err) {
		return resolvConfSnapshot{}, nil
	}
	if err != nil {
		return resolvConfSnapshot{}, err
	}
	snapshot := resolvConfSnapshot{exists: true, mode: info.Mode().Perm()}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(resolvConfPath)
		if err != nil {
			return resolvConfSnapshot{}, err
		}
		snapshot.symlink = target
		return snapshot, nil
	}
	data, err := readFile(resolvConfPath)
	if err != nil {
		return resolvConfSnapshot{}, err
	}
	snapshot.data = data
	return snapshot, nil
}

func restoreResolvConf(snapshot resolvConfSnapshot) {
	_ = removeFile(resolvConfPath)
	if !snapshot.exists {
		return
	}
	if snapshot.symlink != "" {
		_ = os.Symlink(snapshot.symlink, resolvConfPath)
		return
	}
	mode := snapshot.mode
	if mode == 0 {
		mode = 0644
	}
	_ = writeFile(resolvConfPath, snapshot.data, mode)
}

// applyStaticResolvConf disables the systemd-resolved stub and installs a
// regular /etc/resolv.conf using resolvers that were proven to answer.
func applyStaticResolvConf(ctx context.Context, resolvers []string) error {
	snapshot, err := snapshotResolvConf()
	if err != nil {
		return fmt.Errorf("snapshot resolv.conf: %w", err)
	}
	if _, err := runCommand(ctx, "systemctl", "disable", "--now", "systemd-resolved"); err != nil {
		if _, stopErr := runCommand(ctx, "systemctl", "stop", "systemd-resolved"); stopErr != nil {
			return fmt.Errorf("stop systemd-resolved: %w", err)
		}
	}
	if err := removeFile(resolvConfPath); err != nil && !os.IsNotExist(err) {
		restoreResolvConf(snapshot)
		return fmt.Errorf("remove resolv.conf: %w", err)
	}
	if err := writeFile(resolvConfPath, []byte(buildStaticResolvConf(resolvers)), 0644); err != nil {
		restoreResolvConf(snapshot)
		_, _ = runCommand(ctx, "systemctl", "enable", "--now", "systemd-resolved")
		return fmt.Errorf("write static resolv.conf: %w", err)
	}
	return nil
}

func buildStaticResolvConf(resolvers []string) string {
	var b strings.Builder
	b.WriteString("# Managed by ekilied: systemd-resolved could not recover.\n")
	for _, resolver := range resolvers {
		fmt.Fprintf(&b, "nameserver %s\n", resolver)
	}
	b.WriteString("options edns0 trust-ad\n")
	return b.String()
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
	resolvers := append(resolvectlResolvers(ctx), resolvConfResolvers()...)
	return sortedUniqueResolvers(resolvers)
}

func resolvectlResolvers(ctx context.Context) []string {
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := runCommand(cmdCtx, "resolvectl", "dns")
	if err != nil {
		return nil
	}
	return parseResolvectlDNS(out)
}

// configuredResolvers returns every non-loopback upstream already known to
// resolvectl or resolv.conf. Provider resolvers live here even when public DNS
// is blocked, so repair must treat them as candidates.
func configuredResolvers(ctx context.Context) []string {
	resolvers := append(resolvectlResolvers(ctx), resolvConfResolvers()...)
	return sortedUniqueResolvers(resolvers)
}

// repairCandidates puts configured upstreams first, then the public fallbacks.
func repairCandidates(ctx context.Context) []string {
	all := append(configuredResolvers(ctx), candidates...)
	return sortedUniqueResolvers(all)
}

func sortedUniqueResolvers(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		ip := net.ParseIP(strings.TrimSpace(value))
		if ip == nil || ip.IsLoopback() {
			continue
		}
		value = ip.String()
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func shouldRestartResolved(errMsg string) bool {
	msg := strings.ToLower(errMsg)
	return strings.Contains(msg, stubResolver) ||
		strings.Contains(msg, "stale file handle") ||
		strings.Contains(msg, "connection refused")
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
