package jobengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func withSSHNitchTestPaths(t *testing.T) (dir, binary, config, pam, sshrc string) {
	t.Helper()
	if os.PathSeparator != '/' {
		t.Skip("sshnitch fake binaries are unix-only")
	}
	origBinary := sshnitchBinaryPath
	origConfig := sshnitchConfigPath
	origPAM := sshnitchPAMPath
	origSSHRC := sshnitchSSHRCPath
	origArch := sshnitchGOARCH
	origBase := sshnitchReleaseBaseURL
	t.Cleanup(func() {
		sshnitchBinaryPath = origBinary
		sshnitchConfigPath = origConfig
		sshnitchPAMPath = origPAM
		sshnitchSSHRCPath = origSSHRC
		sshnitchGOARCH = origArch
		sshnitchReleaseBaseURL = origBase
	})

	dir = t.TempDir()
	binary = filepath.Join(dir, "sshnitch")
	config = filepath.Join(dir, "etc", "config.json")
	pam = filepath.Join(dir, "pam_sshd")
	sshrc = filepath.Join(dir, "sshrc")
	sshnitchBinaryPath = binary
	sshnitchConfigPath = config
	sshnitchPAMPath = pam
	sshnitchSSHRCPath = sshrc
	return dir, binary, config, pam, sshrc
}

func writeFakeSSHNitch(t *testing.T, path, version, argsFile string) {
	t.Helper()
	script := `#!/bin/sh
echo "$@" >> "` + argsFile + `"
case "$1" in
  --version) echo "sshnitch ` + version + `" ;;
  init)
    topic=""
    server=""
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
        --topic) topic="$2"; shift 2 ;;
        --server) server="$2"; shift 2 ;;
        *) shift ;;
      esac
    done
    mkdir -p "$(dirname "` + argsFile + `.config")"
    printf '{"ntfy_url":"%s/%s","token":"tk_test","ignore_ips":["127.0.0.1"],"priority":4,"timeout_seconds":15}\n' "$server" "$topic" > "` + fakeConfigPath(argsFile) + `"
    echo "config applied"
    ;;
  test) echo "test notification sent to https://ntfy.sh/ek***" ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatalf("write fake sshnitch: %v", err)
	}
}

func fakeConfigPath(argsFile string) string {
	return argsFile + ".config"
}

func TestParseSSHNitchConfigParams(t *testing.T) {
	cfg, err := parseSSHNitchConfigParams(map[string]any{
		"server":         "https://ntfy.sh/",
		"sshnitch_topic": "my-topic_01",
		"sshnitch_token": "tk_secret",
		"attachment":     "https://example.com/banner.png",
		"priority":       float64(3),
		"mode":           "sshrc",
		"ignore_ips":     []any{"10.0.0.0/8", "127.0.0.1", "10.0.0.0/8", "localhost"},
	})
	if err != nil {
		t.Fatalf("parse params: %v", err)
	}
	if cfg.Server != "https://ntfy.sh" || cfg.Topic != "my-topic_01" || cfg.Token != "tk_secret" {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.Priority != 3 || cfg.Mode != "sshrc" || cfg.Attachment == "" || cfg.NoAttachment {
		t.Fatalf("cfg = %+v", cfg)
	}
	if len(cfg.IgnoreIPs) != 3 {
		t.Fatalf("ignore ips = %v, want deduplicated 3 entries", cfg.IgnoreIPs)
	}

	defaults, err := parseSSHNitchConfigParams(map[string]any{"sshnitch_topic": "abc"})
	if err != nil {
		t.Fatalf("parse defaults: %v", err)
	}
	if defaults.Server != sshnitchDefaultServer || defaults.Priority != 4 || defaults.Mode != "pam" {
		t.Fatalf("defaults = %+v", defaults)
	}
}

func TestParseSSHNitchConfigParamsRejectsBadInput(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
	}{
		{name: "missing topic", params: map[string]any{}},
		{name: "bad topic", params: map[string]any{"sshnitch_topic": "bad topic"}},
		{name: "bad server scheme", params: map[string]any{"sshnitch_topic": "ok", "server": "ftp://ntfy.sh"}},
		{name: "bad priority", params: map[string]any{"sshnitch_topic": "ok", "priority": float64(9)}},
		{name: "bad mode", params: map[string]any{"sshnitch_topic": "ok", "mode": "cron"}},
		{name: "bad attachment", params: map[string]any{"sshnitch_topic": "ok", "attachment": "javascript:alert(1)"}},
		{name: "conflicting attachment", params: map[string]any{"sshnitch_topic": "ok", "attachment": "https://example.com/a.png", "no_attachment": true}},
		{name: "bad ignore ip", params: map[string]any{"sshnitch_topic": "ok", "ignore_ips": []any{"not-an-ip"}}},
		{name: "token newline", params: map[string]any{"sshnitch_topic": "ok", "sshnitch_token": "abc\nHeader"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseSSHNitchConfigParams(tc.params); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestReadSSHNitchStatusMasksSecrets(t *testing.T) {
	dir, binary, config, pam, sshrc := withSSHNitchTestPaths(t)
	argsFile := filepath.Join(dir, "args")
	writeFakeSSHNitch(t, binary, "0.1.1", argsFile)

	if err := os.MkdirAll(filepath.Dir(config), 0755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(config, []byte(`{
		"ntfy_url":"https://ntfy.sh/supersecrettopic",
		"token":"tk_secret",
		"attachment":null,
		"ignore_ips":["127.0.0.1"],
		"priority":4,
		"timeout_seconds":15
	}`), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(pam, []byte("session optional pam_exec.so quiet /usr/local/bin/sshnitch\n"), 0644); err != nil {
		t.Fatalf("write pam: %v", err)
	}
	if err := os.WriteFile(sshrc, []byte("# sshnitch is not installed here\n"), 0644); err != nil {
		t.Fatalf("write sshrc: %v", err)
	}

	status := ReadSSHNitchStatus(context.Background())
	if !status.Installed || !status.Configured || status.Version != "0.1.1" {
		t.Fatalf("status = %+v", status)
	}
	if status.TopicHint != "su***" || status.EndpointMasked != "https://ntfy.sh/su***" {
		t.Fatalf("masked endpoint = %q / %q", status.TopicHint, status.EndpointMasked)
	}
	if !status.TokenSet || status.Server != "https://ntfy.sh" || status.Priority == nil || *status.Priority != 4 {
		t.Fatalf("status = %+v", status)
	}
	if !status.Hooks.PAM || status.Hooks.SSHRC {
		t.Fatalf("hooks = %+v, want pam only", status.Hooks)
	}
	encoded, _ := json.Marshal(status)
	if strings.Contains(string(encoded), "supersecrettopic") || strings.Contains(string(encoded), "tk_secret") {
		t.Fatalf("status leaked a secret: %s", encoded)
	}
}

func TestConfigureAndTestSSHNitch(t *testing.T) {
	dir, binary, config, pam, sshrc := withSSHNitchTestPaths(t)
	argsFile := filepath.Join(dir, "args")
	writeFakeSSHNitch(t, binary, "0.1.1", argsFile)
	if err := os.WriteFile(pam, []byte("#%PAM-1.0\n"), 0644); err != nil {
		t.Fatalf("write pam: %v", err)
	}
	if err := os.WriteFile(sshrc, []byte("/usr/local/bin/sshnitch hook >/dev/null 2>&1\n"), 0644); err != nil {
		t.Fatalf("write sshrc: %v", err)
	}
	// Point the fake binary at the test config path by overriding the config
	// file the status reader expects. The action writes no bytes itself.
	origConfig := sshnitchConfigPath
	t.Cleanup(func() { sshnitchConfigPath = origConfig })

	result, err := configureSSHNitch(context.Background(), map[string]any{
		"server":         "https://ntfy.example",
		"sshnitch_topic": "my-secret-topic",
		"sshnitch_token": "tk_secret",
		"priority":       float64(5),
		"mode":           "pam",
		"no_attachment":  true,
		"ignore_ips":     []any{"10.0.0.0/8"},
	}, nil)
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if result.Status.Hooks.PAM {
		t.Fatalf("hooks = %+v, fake init does not edit hooks", result.Status.Hooks)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	args := string(rawArgs)
	for _, want := range []string{
		"init --force --topic my-secret-topic --server https://ntfy.example --priority 5 --mode pam",
		"--no-attachment",
		"--token tk_secret",
		"--ignore 10.0.0.0/8",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("shnitch args %q missing %q", args, want)
		}
	}
	if _, err := os.Stat(config); err == nil {
		t.Fatalf("test config should not exist at %s", config)
	}
	if sshnitchFileHasHook(sshrc) {
		t.Fatalf("stale sshrc hook was not removed: %s", mustReadFile(t, sshrc))
	}

	// testSSHNitch requires the config to read as configured. Write the fake
	// config at the configured path and run the test action.
	if err := os.MkdirAll(filepath.Dir(config), 0755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(config, []byte(`{"ntfy_url":"https://ntfy.example/my-secret-topic","token":"tk_secret","priority":5,"timeout_seconds":15}`), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	testResult, err := testSSHNitch(context.Background(), nil)
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !testResult.Sent || !testResult.Status.Configured {
		t.Fatalf("test result = %+v", testResult)
	}
}

func TestUpdateSSHNitchBinaryVerifiesChecksum(t *testing.T) {
	_, binary, _, _, _ := withSSHNitchTestPaths(t)
	origClient := sshnitchHTTPClient
	t.Cleanup(func() { sshnitchHTTPClient = origClient })
	sshnitchGOARCH = "amd64"

	newBinary := []byte("#!/bin/sh\necho \"sshnitch 0.2.0\"\n")
	sum := sha256.Sum256(newBinary)
	checksum := hex.EncodeToString(sum[:]) + "  sshnitch-linux-x86_64\n"

	var tamper bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sshnitch-linux-x86_64":
			w.Write(newBinary)
		case "/sshnitch-linux-x86_64.sha256":
			if tamper {
				w.Write([]byte(strings.Repeat("0", 64) + "  sshnitch-linux-x86_64\n"))
				return
			}
			w.Write([]byte(checksum))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	sshnitchReleaseBaseURL = server.URL

	// Existing old binary should be replaced after checksum and smoke test.
	argsFile := filepath.Join(t.TempDir(), "args")
	writeFakeSSHNitch(t, binary, "0.1.1", argsFile)

	result, err := updateSSHNitchBinary(context.Background(), nil)
	if err != nil {
		t.Fatalf("update binary: %v", err)
	}
	if !result.Changed || result.PreviousVersion != "0.1.1" || result.Version != "0.2.0" {
		t.Fatalf("update result = %+v", result)
	}
	installed, err := os.ReadFile(binary)
	if err != nil {
		t.Fatalf("read installed binary: %v", err)
	}
	if string(installed) != string(newBinary) {
		t.Fatal("installed binary was not replaced")
	}

	// A bad checksum must fail before touching the installed binary.
	tamper = true
	if _, err := updateSSHNitchBinary(context.Background(), nil); err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	installed, _ = os.ReadFile(binary)
	if string(installed) != string(newBinary) {
		t.Fatal("installed binary changed after failed checksum")
	}
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestValidateActionParamsSSHNitch(t *testing.T) {
	if err := validateActionParams("sshnitch_configure", map[string]any{"sshnitch_topic": "ok"}); err != nil {
		t.Fatalf("valid sshnitch params rejected: %v", err)
	}
	if err := validateActionParams("sshnitch_configure", map[string]any{}); err == nil {
		t.Fatal("missing topic should be rejected before execution")
	}
	if err := validateActionParams("sshnitch_configure", map[string]any{
		"sshnitch_topic": "ok",
		"mode":           "cron",
	}); err == nil {
		t.Fatal("bad mode should be rejected before execution")
	}
}

func TestExecuteSSHNitchStatusAction(t *testing.T) {
	dir, binary, _, _, _ := withSSHNitchTestPaths(t)
	argsFile := filepath.Join(dir, "args")
	writeFakeSSHNitch(t, binary, "0.1.1", argsFile)

	client := &fakeJobClient{}
	engine := NewJobEngine(client)
	engine.Execute(context.Background(), 77, "sshnitch_status", map[string]any{})

	completions := client.allCompletions()
	if len(completions) != 1 || completions[0].status != "success" {
		t.Fatalf("completions = %+v, want one success", completions)
	}
	if !strings.Contains(strings.Join(client.allLines(), "\n"), "installed=true") {
		t.Fatalf("logs = %v, want sshnitch status summary", client.allLines())
	}

	engine.Execute(context.Background(), 78, "sshnitch_configure", map[string]any{})
	completions = client.allCompletions()
	if len(completions) != 2 || completions[1].status != "failed" {
		t.Fatalf("invalid configure completion = %+v, want failed", completions)
	}
}
