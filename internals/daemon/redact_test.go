package daemon

import (
	"strings"
	"testing"
)

func TestJobParamKeyListNeverIncludesValues(t *testing.T) {
	params := map[string]any{
		"content":   "DB_PASSWORD=super-secret",
		"env":       map[string]any{"API_KEY": "also-secret"},
		"git_token": "ghs_live_token",
		"site_id":   float64(42),
		"site_name": "my-site",
	}

	got := jobParamKeyList(params)

	for _, secret := range []string{"super-secret", "also-secret", "ghs_live_token"} {
		if strings.Contains(got, secret) {
			t.Fatalf("log line leaked %q: %s", secret, got)
		}
	}
	want := "keys=[content env git_token site_id site_name]"
	if got != want {
		t.Fatalf("jobParamKeyList = %q, want %q", got, want)
	}
}

func TestJobParamKeyListHandlesNil(t *testing.T) {
	if got := jobParamKeyList(nil); got != "keys=[]" {
		t.Fatalf("jobParamKeyList(nil) = %q", got)
	}
}

func TestResultKeyListNeverIncludesContent(t *testing.T) {
	result := map[string]string{"content": "APP_KEY=super-secret"}
	got := resultKeyList(result)

	if strings.Contains(got, "super-secret") {
		t.Fatalf("log line leaked result content: %s", got)
	}
	if got != "result_keys=[content]" {
		t.Fatalf("resultKeyList = %q, want result_keys=[content]", got)
	}
}

func TestResultKeyListHandlesNestedMaps(t *testing.T) {
	result := map[string]any{
		"content": "SECRET",
		"meta":    map[string]any{"token": "TOKEN"},
	}
	got := resultKeyList(result)
	if strings.Contains(got, "SECRET") || strings.Contains(got, "TOKEN") {
		t.Fatalf("log line leaked result values: %s", got)
	}
	if got != "result_keys=[content meta]" {
		t.Fatalf("resultKeyList = %q, want result_keys=[content meta]", got)
	}
}

func TestResultKeyListHandlesScalars(t *testing.T) {
	got := resultKeyList("SECRET")
	if strings.Contains(got, "SECRET") {
		t.Fatalf("log line leaked scalar result: %s", got)
	}
	if !strings.Contains(got, "result_type=string") {
		t.Fatalf("resultKeyList = %q, want result_type=string", got)
	}
}
