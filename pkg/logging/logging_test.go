package logging

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func resetForTest(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		_ = initWithWriter("info", "text", os.Stderr)
	})
}

func TestLevelFiltering(t *testing.T) {
	resetForTest(t)
	var buf bytes.Buffer
	if err := initWithWriter("warn", "text", &buf); err != nil {
		t.Fatalf("init: %v", err)
	}
	log := For("test")
	log.Debug("debug line")
	log.Info("info line")
	log.Warn("warn line")
	out := buf.String()
	if strings.Contains(out, "debug line") || strings.Contains(out, "info line") {
		t.Fatalf("filtered output leaked lower levels:\n%s", out)
	}
	if !strings.Contains(out, "warn line") {
		t.Fatalf("warn line missing:\n%s", out)
	}
	if !strings.Contains(out, "component=test") {
		t.Fatalf("component field missing:\n%s", out)
	}
}

func TestSecretKeysAreRedacted(t *testing.T) {
	resetForTest(t)
	var buf bytes.Buffer
	if err := initWithWriter("info", "json", &buf); err != nil {
		t.Fatalf("init: %v", err)
	}
	For("ws").Info("connected", "token", "super-secret", "job_id", 7)
	out := buf.String()
	if strings.Contains(out, "super-secret") {
		t.Fatalf("secret leaked into log: %s", out)
	}
	if !strings.Contains(out, "[REDACTED]") || !strings.Contains(out, `"job_id":7`) {
		t.Fatalf("structured fields missing: %s", out)
	}
}

func TestParseLevel(t *testing.T) {
	for value, want := range map[string]string{
		"debug": "DEBUG",
		"info":  "INFO",
		"warn":  "WARN",
		"error": "ERROR",
	} {
		level, err := ParseLevel(value)
		if err != nil {
			t.Fatalf("ParseLevel(%q): %v", value, err)
		}
		if level.String() != want {
			t.Fatalf("ParseLevel(%q) = %s, want %s", value, level, want)
		}
	}
	if _, err := ParseLevel("verbose"); err == nil {
		t.Fatal("unknown level must fail")
	}
}

func TestInvalidFormatFails(t *testing.T) {
	if _, err := normalizeFormat("xml"); err == nil {
		t.Fatal("unknown format must fail")
	}
}
