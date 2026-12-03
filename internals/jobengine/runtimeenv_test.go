package jobengine

import (
	"strings"
	"testing"
)

func TestParseEnvContent(t *testing.T) {
	env := parseEnvContent(strings.Join([]string{
		"# comment",
		"",
		"APP_ENV=e2e",
		"export PORT=4100",
		`QUOTED="two words"`,
		"SINGLE='one word'",
		"DUP=first",
		"DUP=second",
		"URL=https://example.com/?a=b",
		"NOT_A_PAIR",
	}, "\n"))

	cases := map[string]string{
		"APP_ENV": "e2e",
		"PORT":    "4100",
		"QUOTED":  "two words",
		"SINGLE":  "one word",
		"DUP":     "second",
		"URL":     "https://example.com/?a=b",
	}
	for key, want := range cases {
		if got := env[key]; got != want {
			t.Errorf("parseEnvContent[%q] = %q, want %q", key, got, want)
		}
	}
	if _, ok := env["NOT_A_PAIR"]; ok {
		t.Error("lines without '=' must be skipped")
	}
	if parseEnvContent("# only comments\n\n") != nil {
		t.Error("content without pairs must return nil")
	}
}

func TestMergeRuntimeEnvPrecedence(t *testing.T) {
	base := []string{"PATH=/usr/bin", "APP_ENV=base", "FOO=base"}
	fileEnv := map[string]string{"APP_ENV": "file", "BAR": "file"}
	platform := map[string]string{"PORT": "4100", "SITE_NAME": "my-site", "HOME": "/opt/ekilie/sites/my-site/.home"}

	got := mergeRuntimeEnv(base, fileEnv, platform)
	want := []string{
		"APP_ENV=file", // .env beats the daemon environment
		"BAR=file",
		"FOO=base",
		"HOME=/opt/ekilie/sites/my-site/.home",
		"PATH=/usr/bin",
		"PORT=4100", // platform beats everything
		"SITE_NAME=my-site",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("mergeRuntimeEnv = %v, want %v", got, want)
	}
}

func TestSitePortResolution(t *testing.T) {
	cases := []struct {
		name    string
		params  map[string]any
		fileEnv map[string]string
		want    int
	}{
		{"float param wins", map[string]any{"port": float64(4100)}, map[string]string{"PORT": "9999"}, 4100},
		{"int param wins", map[string]any{"port": 4200}, nil, 4200},
		{"env fallback", map[string]any{}, map[string]string{"PORT": "4300"}, 4300},
		{"default fallback", map[string]any{}, nil, defaultSitePort},
		{"zero param falls back", map[string]any{"port": float64(0)}, nil, defaultSitePort},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sitePort(tc.params, tc.fileEnv); got != tc.want {
				t.Fatalf("sitePort = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestWorkerEnvironmentSection(t *testing.T) {
	section := workerEnvironmentSection(map[string]string{
		"PORT":      "4100",
		"SITE_NAME": "my-site",
		"APP_ENV":   "e2e",
	})
	want := `environment=APP_ENV="e2e",PORT="4100",SITE_NAME="my-site"` + "\n"
	if section != want {
		t.Fatalf("workerEnvironmentSection = %q, want %q", section, want)
	}
	if workerEnvironmentSection(nil) != "" {
		t.Fatal("empty env must produce an empty section")
	}
}

func TestAugmentPathValue(t *testing.T) {
	exist := map[string]bool{"/usr/local/go/bin": true, "/root/.cargo/bin": true}
	exists := func(path string) bool { return exist[path] }

	got := augmentPathValue("/usr/local/bin:/usr/bin", []string{"/usr/local/go/bin", "/missing/bin", "/root/.cargo/bin"}, exists)
	want := "/usr/local/bin:/usr/bin:/usr/local/go/bin:/root/.cargo/bin"
	if got != want {
		t.Fatalf("augmentPathValue = %q, want %q", got, want)
	}

	// Already-present entries are not duplicated.
	got = augmentPathValue("/usr/local/go/bin:/usr/bin", []string{"/usr/local/go/bin"}, exists)
	if got != "/usr/local/go/bin:/usr/bin" {
		t.Fatalf("augmentPathValue duplicated an entry: %q", got)
	}
}

func TestAugmentEnvPath(t *testing.T) {
	exists := func(path string) bool { return path == "/opt/toolchain/bin" }

	env := augmentEnvPathWith([]string{"HOME=/root", "PATH=/usr/bin"}, []string{"/opt/toolchain/bin"}, exists)
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "PATH=/usr/bin:/opt/toolchain/bin") {
		t.Fatalf("augmentEnvPath did not extend PATH: %v", env)
	}

	// A missing PATH entry is appended rather than dropped.
	env = augmentEnvPathWith([]string{"HOME=/root"}, []string{"/opt/toolchain/bin"}, exists)
	joined = strings.Join(env, "\n")
	if !strings.Contains(joined, "PATH=/opt/toolchain/bin") {
		t.Fatalf("augmentEnvPath did not add PATH: %v", env)
	}
}
