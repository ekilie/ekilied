package jobengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// sshnitchDefaultServer is the default ntfy base URL when the control
	// plane does not specify one.
	sshnitchDefaultServer = "https://ntfy.sh"

	// sshnitchRepo is the public release repository for the sshnitch binary.
	sshnitchRepo = "tacherasasi/sshnitch"

	sshnitchDefaultBinaryPath = "/usr/local/bin/sshnitch"
	sshnitchDefaultConfigPath = "/etc/sshnitch/config.json"
	sshnitchDefaultPAMPath    = "/etc/pam.d/sshd"
	sshnitchDefaultSSHRCPath  = "/etc/ssh/sshrc"

	sshnitchMaxBinaryBytes = 32 << 20
	sshnitchMaxConfigBytes = 64 << 10
	sshnitchMaxHookBytes   = 256 << 10
	sshnitchMaxURLBytes    = 512
	sshnitchMaxTokenBytes  = 512
	sshnitchMaxIgnoreRules = 64
)

var sshnitchTopicPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Paths, download settings and the clock are package variables so tests can
// point them at temp dirs and an httptest server without touching the host.
var (
	sshnitchBinaryPath     = sshnitchDefaultBinaryPath
	sshnitchConfigPath     = sshnitchDefaultConfigPath
	sshnitchPAMPath        = sshnitchDefaultPAMPath
	sshnitchSSHRCPath      = sshnitchDefaultSSHRCPath
	sshnitchReleaseBaseURL = "https://github.com/" + sshnitchRepo + "/releases/latest/download"
	sshnitchHTTPClient     = &http.Client{Timeout: 90 * time.Second}
	sshnitchGOARCH         = runtime.GOARCH
	sshnitchMu             sync.Mutex
)

// SSHNitchConfigParams are the sanitized parameters for one configure job.
// Topic and token travel in explicit sensitive job keys so the control plane
// can strip them from job history after completion.
type SSHNitchConfigParams struct {
	Server       string   `json:"server"`
	Topic        string   `json:"sshnitch_topic"`
	Token        string   `json:"sshnitch_token,omitempty"`
	Attachment   string   `json:"attachment,omitempty"`
	NoAttachment bool     `json:"no_attachment,omitempty"`
	Priority     int      `json:"priority"`
	Mode         string   `json:"mode"`
	IgnoreIPs    []string `json:"ignore_ips,omitempty"`
}

// SSHNitchHooks reports which login hook files currently reference sshnitch.
type SSHNitchHooks struct {
	PAM   bool `json:"pam"`
	SSHRC bool `json:"sshrc"`
}

// SSHNitchStatus is the non-secret view of the host's sshnitch install.
// The ntfy topic is masked and the bearer token is reduced to a boolean.
type SSHNitchStatus struct {
	Installed      bool          `json:"installed"`
	Version        string        `json:"version,omitempty"`
	Configured     bool          `json:"configured"`
	Server         string        `json:"server,omitempty"`
	TopicHint      string        `json:"topic_hint,omitempty"`
	EndpointMasked string        `json:"endpoint_masked,omitempty"`
	TokenSet       bool          `json:"token_set"`
	Attachment     string        `json:"attachment,omitempty"`
	Priority       *int          `json:"priority,omitempty"`
	IgnoreIPs      []string      `json:"ignore_ips,omitempty"`
	IgnoreUsers    []string      `json:"ignore_users,omitempty"`
	TimeoutSeconds int           `json:"timeout_seconds,omitempty"`
	Hooks          SSHNitchHooks `json:"hooks"`
	ConfigError    string        `json:"config_error,omitempty"`
}

// SSHNitchActionResult is the common job result shape for every sshnitch
// action. Operation specific fields are merged alongside Status.
type SSHNitchActionResult struct {
	Status          SSHNitchStatus `json:"status"`
	PreviousVersion string         `json:"previous_version,omitempty"`
	Version         string         `json:"version,omitempty"`
	Changed         bool           `json:"changed,omitempty"`
	Sent            bool           `json:"sent,omitempty"`
}

type sshnitchFileConfig struct {
	NtfyURL        string   `json:"ntfy_url"`
	Token          *string  `json:"token"`
	Attachment     *string  `json:"attachment"`
	IgnoreIPs      []string `json:"ignore_ips"`
	IgnoreUsers    []string `json:"ignore_users"`
	Tags           string   `json:"tags"`
	Priority       *int     `json:"priority"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

// SSHNitchInstalled reports whether the sshnitch binary exists on this host.
func SSHNitchInstalled() bool {
	_, err := os.Stat(sshnitchBinaryPath)
	return err == nil
}

func sshnitchVersion(ctx context.Context) string {
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, sshnitchBinaryPath, "--version")
	prepareCommand(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) >= 2 {
		return fields[1]
	}
	return strings.TrimSpace(string(out))
}

// ReadSSHNitchStatus inspects the binary, config and hook files without
// logging any secret. It never returns the full topic or bearer token.
func ReadSSHNitchStatus(ctx context.Context) SSHNitchStatus {
	status := SSHNitchStatus{
		Installed: SSHNitchInstalled(),
		Hooks: SSHNitchHooks{
			PAM:   sshnitchFileHasHook(sshnitchPAMPath),
			SSHRC: sshnitchFileHasHook(sshnitchSSHRCPath),
		},
	}
	if !status.Installed {
		return status
	}
	status.Version = sshnitchVersion(ctx)

	data, err := os.ReadFile(sshnitchConfigPath)
	if err != nil {
		if !os.IsNotExist(err) {
			status.ConfigError = "unable to read config"
		}
		return status
	}
	if len(data) > sshnitchMaxConfigBytes {
		status.ConfigError = "config file is too large"
		return status
	}
	var cfg sshnitchFileConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		status.ConfigError = "invalid config"
		return status
	}
	if strings.TrimSpace(cfg.NtfyURL) == "" {
		status.ConfigError = "missing ntfy endpoint"
		return status
	}

	server, topic, ok := splitSSHNitchEndpoint(cfg.NtfyURL)
	if !ok {
		server = cfg.NtfyURL
	}
	status.Configured = true
	status.Server = server
	status.TopicHint = maskSSHNitchTopic(topic)
	if status.TopicHint != "" {
		status.EndpointMasked = strings.TrimRight(server, "/") + "/" + status.TopicHint
	} else {
		status.EndpointMasked = server
	}
	status.TokenSet = cfg.Token != nil && strings.TrimSpace(*cfg.Token) != ""
	if cfg.Attachment != nil {
		status.Attachment = *cfg.Attachment
	}
	status.Priority = cfg.Priority
	status.IgnoreIPs = append([]string(nil), cfg.IgnoreIPs...)
	status.IgnoreUsers = append([]string(nil), cfg.IgnoreUsers...)
	status.TimeoutSeconds = cfg.TimeoutSeconds
	return status
}

func sshnitchFileHasHook(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > sshnitchMaxHookBytes {
		return false
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "sshnitch") {
			return true
		}
	}
	return false
}

func splitSSHNitchEndpoint(endpoint string) (string, string, bool) {
	scheme := strings.Index(endpoint, "://")
	if scheme < 0 {
		return "", "", false
	}
	slash := strings.LastIndex(endpoint, "/")
	if slash <= scheme+2 || slash+1 >= len(endpoint) {
		return "", "", false
	}
	return endpoint[:slash], endpoint[slash+1:], true
}

func maskSSHNitchTopic(topic string) string {
	if topic == "" {
		return ""
	}
	keep := min(len(topic), 2)
	return topic[:keep] + "***"
}

func parseSSHNitchConfigParams(params map[string]any) (SSHNitchConfigParams, error) {
	var cfg SSHNitchConfigParams

	cfg.Server, _ = params["server"].(string)
	cfg.Server = strings.TrimSpace(cfg.Server)
	if cfg.Server == "" {
		cfg.Server = sshnitchDefaultServer
	}
	if err := validateSSHNitchURL(cfg.Server, "server"); err != nil {
		return cfg, err
	}
	cfg.Server = strings.TrimRight(cfg.Server, "/")

	cfg.Topic, _ = params["sshnitch_topic"].(string)
	cfg.Topic = strings.TrimSpace(cfg.Topic)
	if !sshnitchTopicPattern.MatchString(cfg.Topic) {
		return cfg, fmt.Errorf("invalid topic: must be 1-64 characters of A-Z a-z 0-9 - _")
	}

	cfg.Token, _ = params["sshnitch_token"].(string)
	if err := validateSSHNitchSecret(cfg.Token, "token"); err != nil {
		return cfg, err
	}

	cfg.Attachment, _ = params["attachment"].(string)
	cfg.Attachment = strings.TrimSpace(cfg.Attachment)
	if cfg.Attachment != "" {
		if err := validateSSHNitchURL(cfg.Attachment, "attachment"); err != nil {
			return cfg, err
		}
	}
	cfg.NoAttachment, _ = params["no_attachment"].(bool)
	if cfg.NoAttachment && cfg.Attachment != "" {
		return cfg, fmt.Errorf("attachment and no_attachment cannot both be set")
	}

	priority := 0
	if raw, ok := params["priority"]; ok && raw != nil {
		n, err := sshnitchIntParam(raw)
		if err != nil {
			return cfg, fmt.Errorf("invalid priority: must be between 1 and 5")
		}
		priority = n
	}
	if priority == 0 {
		priority = 4
	}
	if priority < 1 || priority > 5 {
		return cfg, fmt.Errorf("invalid priority: must be between 1 and 5")
	}
	cfg.Priority = priority

	cfg.Mode, _ = params["mode"].(string)
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "pam"
	}
	if cfg.Mode != "pam" && cfg.Mode != "sshrc" {
		return cfg, fmt.Errorf("invalid mode: must be pam or sshrc")
	}

	ignores, err := parseSSHNitchIgnoreIPs(params["ignore_ips"])
	if err != nil {
		return cfg, err
	}
	cfg.IgnoreIPs = ignores
	return cfg, nil
}

func sshnitchIntParam(value any) (int, error) {
	switch v := value.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		if v != float64(int(v)) {
			return 0, fmt.Errorf("not an integer")
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		return int(n), err
	case string:
		return strconv.Atoi(strings.TrimSpace(v))
	default:
		return 0, fmt.Errorf("not a number")
	}
}

func validateSSHNitchURL(raw, label string) error {
	if len(raw) == 0 || len(raw) > sshnitchMaxURLBytes {
		return fmt.Errorf("invalid %s: must be an http:// or https:// URL", label)
	}
	if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
		return fmt.Errorf("invalid %s: must be an http:// or https:// URL", label)
	}
	for _, c := range raw {
		if c <= 0x20 || c == 0x7f {
			return fmt.Errorf("invalid %s: must not contain spaces or control characters", label)
		}
	}
	return nil
}

func validateSSHNitchSecret(raw, label string) error {
	if len(raw) > sshnitchMaxTokenBytes {
		return fmt.Errorf("invalid %s: too long", label)
	}
	for _, c := range raw {
		if c <= 0x20 || c == 0x7f {
			return fmt.Errorf("invalid %s: must not contain spaces or control characters", label)
		}
	}
	return nil
}

func parseSSHNitchIgnoreIPs(value any) ([]string, error) {
	var raw []string
	switch v := value.(type) {
	case nil:
		return nil, nil
	case string:
		if strings.TrimSpace(v) != "" {
			raw = append(raw, v)
		}
	case []string:
		raw = append(raw, v...)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				raw = append(raw, s)
			}
		}
	default:
		return nil, fmt.Errorf("invalid ignore_ips: must be a list of IP addresses or CIDRs")
	}

	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, min(len(raw), sshnitchMaxIgnoreRules))
	for _, entry := range raw {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if len(entry) > 64 || strings.ContainsAny(entry, " \t\r\n") {
			return nil, fmt.Errorf("invalid ignore address %q", entry)
		}
		if strings.EqualFold(entry, "localhost") {
			if !seen["localhost"] {
				seen["localhost"] = true
				out = append(out, "localhost")
			}
		} else if net.ParseIP(entry) == nil {
			if _, _, err := net.ParseCIDR(entry); err != nil {
				return nil, fmt.Errorf("invalid ignore address %q: must be an IP, CIDR or localhost", entry)
			}
			if !seen[entry] {
				seen[entry] = true
				out = append(out, entry)
			}
		} else if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
		if len(out) > sshnitchMaxIgnoreRules {
			return nil, fmt.Errorf("too many ignore rules (max %d)", sshnitchMaxIgnoreRules)
		}
	}
	return out, nil
}

// configureSSHNitch installs the binary if needed and applies the desired
// config with sshnitch init --force. It returns the non-secret status.
func configureSSHNitch(ctx context.Context, params map[string]any, out io.Writer) (SSHNitchActionResult, error) {
	cfg, err := parseSSHNitchConfigParams(params)
	if err != nil {
		return SSHNitchActionResult{}, err
	}

	sshnitchMu.Lock()
	defer sshnitchMu.Unlock()

	if !SSHNitchInstalled() {
		if err := installSSHNitchBinary(ctx, out); err != nil {
			return SSHNitchActionResult{}, fmt.Errorf("install sshnitch: %w", err)
		}
	}

	args := []string{
		"init",
		"--force",
		"--topic", cfg.Topic,
		"--server", cfg.Server,
		"--priority", strconv.Itoa(cfg.Priority),
		"--mode", cfg.Mode,
		"--binary", sshnitchBinaryPath,
		"--config", sshnitchConfigPath,
	}
	if cfg.NoAttachment {
		args = append(args, "--no-attachment")
	} else if cfg.Attachment != "" {
		args = append(args, "--attachment", cfg.Attachment)
	}
	if cfg.Token != "" {
		args = append(args, "--token", cfg.Token)
	}
	for _, ip := range cfg.IgnoreIPs {
		args = append(args, "--ignore", ip)
	}
	if err := run(ctx, out, sshnitchBinaryPath, args...); err != nil {
		return SSHNitchActionResult{}, fmt.Errorf("apply sshnitch config: %w", err)
	}
	// sshnitch init adds the hook for the selected mode but leaves the other
	// hook file untouched. Remove active sshnitch lines from the unused hook
	// so switching between pam and sshrc never sends duplicate alerts.
	unusedHook := sshnitchSSHRCPath
	if cfg.Mode == "sshrc" {
		unusedHook = sshnitchPAMPath
	}
	if err := removeSSHNitchHook(unusedHook); err != nil {
		return SSHNitchActionResult{}, fmt.Errorf("clean up previous sshnitch hook: %w", err)
	}
	status := ReadSSHNitchStatus(ctx)
	return SSHNitchActionResult{Status: status}, nil
}

func removeSSHNitchHook(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(data) > sshnitchMaxHookBytes {
		return fmt.Errorf("%s is too large", path)
	}
	lines := strings.Split(string(data), "\n")
	kept := make([]string, 0, len(lines))
	changed := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line != "" && !strings.HasPrefix(line, "#") && strings.Contains(line, "sshnitch") {
			changed = true
			continue
		}
		kept = append(kept, raw)
	}
	if !changed {
		return nil
	}
	backup := path + ".sshnitch.bak"
	if _, statErr := os.Stat(backup); os.IsNotExist(statErr) {
		_ = os.WriteFile(backup, data, 0600)
	}
	out := strings.Join(kept, "\n")
	if strings.HasSuffix(string(data), "\n") && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return writeFileAtomic(path, []byte(out), 0644)
}

// testSSHNitch sends one test notification using the installed config.
func testSSHNitch(ctx context.Context, out io.Writer) (SSHNitchActionResult, error) {
	sshnitchMu.Lock()
	defer sshnitchMu.Unlock()

	if !SSHNitchInstalled() {
		return SSHNitchActionResult{}, fmt.Errorf("sshnitch is not installed")
	}
	status := ReadSSHNitchStatus(ctx)
	if !status.Configured {
		return SSHNitchActionResult{}, fmt.Errorf("sshnitch is not configured")
	}
	if err := run(ctx, out, sshnitchBinaryPath, "test", "--config", sshnitchConfigPath); err != nil {
		return SSHNitchActionResult{}, fmt.Errorf("send test notification: %w", err)
	}
	status = ReadSSHNitchStatus(ctx)
	return SSHNitchActionResult{Status: status, Sent: true}, nil
}

// updateSSHNitchBinary downloads the latest release binary, verifies its
// published sha256, smoke tests it and atomically replaces the installed copy.
func updateSSHNitchBinary(ctx context.Context, out io.Writer) (SSHNitchActionResult, error) {
	sshnitchMu.Lock()
	defer sshnitchMu.Unlock()

	previous := ""
	if SSHNitchInstalled() {
		previous = sshnitchVersion(ctx)
	}
	if err := installSSHNitchBinary(ctx, out); err != nil {
		return SSHNitchActionResult{}, err
	}
	status := ReadSSHNitchStatus(ctx)
	return SSHNitchActionResult{
		Status:          status,
		PreviousVersion: previous,
		Version:         status.Version,
		Changed:         previous == "" || previous != status.Version,
	}, nil
}

func installSSHNitchBinary(ctx context.Context, out io.Writer) error {
	binaryURL, checksumURL, _, err := sshnitchReleaseURLs(sshnitchGOARCH)
	if err != nil {
		return err
	}
	if out != nil {
		fmt.Fprintf(out, "downloading %s\n", binaryURL)
	}
	data, err := downloadSSHNitchFile(ctx, binaryURL, sshnitchMaxBinaryBytes)
	if err != nil {
		return fmt.Errorf("download binary: %w", err)
	}
	checksumData, err := downloadSSHNitchFile(ctx, checksumURL, 4096)
	if err != nil {
		return fmt.Errorf("download checksum: %w", err)
	}
	expected, err := parseSSHNitchChecksum(checksumData)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	actual := hex.EncodeToString(sum[:])
	if !strings.EqualFold(expected, actual) {
		return fmt.Errorf("checksum mismatch for sshnitch binary")
	}
	if err := writeFileAtomicWith(sshnitchBinaryPath, data, 0755, func(tmpPath string) error {
		return smokeTestSSHNitchBinary(ctx, tmpPath)
	}); err != nil {
		return fmt.Errorf("install binary: %w", err)
	}
	return nil
}

func sshnitchReleaseURLs(goarch string) (binaryURL, checksumURL, asset string, err error) {
	var arch string
	switch goarch {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	default:
		return "", "", "", fmt.Errorf("unsupported architecture %q", goarch)
	}
	asset = "sshnitch-linux-" + arch
	base := strings.TrimRight(sshnitchReleaseBaseURL, "/")
	return base + "/" + asset, base + "/" + asset + ".sha256", asset, nil
}

func downloadSSHNitchFile(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(runCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ekilied")
	resp, err := sshnitchHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	limited := io.LimitReader(resp.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("download exceeded size limit")
	}
	return data, nil
}

func parseSSHNitchChecksum(data []byte) (string, error) {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return "", errors.New("empty checksum file")
	}
	sum := strings.ToLower(fields[0])
	if len(sum) != 64 {
		return "", errors.New("invalid checksum file")
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", errors.New("invalid checksum file")
	}
	return sum, nil
}

func smokeTestSSHNitchBinary(ctx context.Context, path string) error {
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, path, "--version")
	prepareCommand(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("new sshnitch binary failed --version: %w", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(out)), "sshnitch ") {
		return fmt.Errorf("new sshnitch binary returned unexpected version output")
	}
	return nil
}
