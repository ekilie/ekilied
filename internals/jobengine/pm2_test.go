package jobengine

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func withPM2Stubs(t *testing.T, installed, unitExists bool, run func(context.Context, ...string) ([]byte, error)) *[]string {
	t.Helper()
	prevLook, prevRun, prevStat := lookPathPM2, runPM2, pm2UnitExists
	calls := []string{}
	lookPathPM2 = func(string) (string, error) {
		if !installed {
			return "", errors.New("pm2 not found")
		}
		return "/usr/bin/pm2", nil
	}
	runPM2 = func(ctx context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if run != nil {
			return run(ctx, args...)
		}
		return nil, nil
	}
	pm2UnitExists = func(string) bool { return unitExists }
	t.Cleanup(func() {
		lookPathPM2, runPM2, pm2UnitExists = prevLook, prevRun, prevStat
	})
	return &calls
}

func discard(string, ...any) {}

func TestPersistPM2StateNoPM2(t *testing.T) {
	calls := withPM2Stubs(t, false, false, nil)
	persistPM2State(context.Background(), discard)
	if len(*calls) != 0 {
		t.Fatalf("expected no pm2 calls, got %v", *calls)
	}
}

func TestPersistPM2StateSavesAndInstallsStartup(t *testing.T) {
	calls := withPM2Stubs(t, true, false, nil)
	persistPM2State(context.Background(), discard)
	want := []string{"save", "startup systemd -u root --hp /root"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Fatalf("pm2 calls = %v, want %v", *calls, want)
	}
}

func TestPersistPM2StateSkipsStartupWhenUnitExists(t *testing.T) {
	calls := withPM2Stubs(t, true, true, nil)
	persistPM2State(context.Background(), discard)
	if len(*calls) != 1 || (*calls)[0] != "save" {
		t.Fatalf("pm2 calls = %v, want only save", *calls)
	}
}

func TestPersistPM2StateSaveFailureSkipsStartup(t *testing.T) {
	calls := withPM2Stubs(t, true, false, func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "save" {
			return []byte("boom"), errors.New("save failed")
		}
		return nil, nil
	})
	persistPM2State(context.Background(), discard)
	if len(*calls) != 1 || (*calls)[0] != "save" {
		t.Fatalf("pm2 calls = %v, want only the failed save", *calls)
	}
}

func TestEnsurePM2PersistenceInstallsUnit(t *testing.T) {
	calls := withPM2Stubs(t, true, false, nil)
	EnsurePM2Persistence(context.Background())
	want := []string{"startup systemd -u root --hp /root", "jlist"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Fatalf("pm2 calls = %v, want %v", *calls, want)
	}
}

func TestEnsurePM2PersistenceNoPM2(t *testing.T) {
	calls := withPM2Stubs(t, false, false, nil)
	EnsurePM2Persistence(context.Background())
	if len(*calls) != 0 {
		t.Fatalf("expected no pm2 calls, got %v", *calls)
	}
}

func TestEnsurePM2PersistenceSavesRunningProcesses(t *testing.T) {
	calls := withPM2Stubs(t, true, true, func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "jlist" {
			return []byte(`[{"name":"site-a"},{"name":"site-b"}]`), nil
		}
		return nil, nil
	})
	EnsurePM2Persistence(context.Background())
	want := []string{"jlist", "save"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Fatalf("pm2 calls = %v, want %v", *calls, want)
	}
}

func TestEnsurePM2PersistenceSkipsEmptySave(t *testing.T) {
	calls := withPM2Stubs(t, true, true, func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "jlist" {
			return []byte("[]"), nil
		}
		return nil, nil
	})
	EnsurePM2Persistence(context.Background())
	want := []string{"jlist"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Fatalf("pm2 calls = %v, want %v", *calls, want)
	}
}

func TestPM2Home(t *testing.T) {
	t.Run("explicit PM2_HOME wins", func(t *testing.T) {
		t.Setenv("PM2_HOME", "/var/lib/pm2")
		t.Setenv("HOME", "/root")
		if got := pm2Home(); got != "/var/lib/pm2" {
			t.Fatalf("pm2Home = %q, want /var/lib/pm2", got)
		}
	})
	t.Run("falls back to HOME", func(t *testing.T) {
		t.Setenv("PM2_HOME", "")
		t.Setenv("HOME", "/home/ekilie")
		if got := pm2Home(); got != "/home/ekilie/.pm2" {
			t.Fatalf("pm2Home = %q, want /home/ekilie/.pm2", got)
		}
	})
}

func TestParsePM2List(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want int
	}{
		{"empty", "[]", 0},
		{"two", `[{"name":"a"},{"name":"b"}]`, 2},
		{"leading warnings", "[PM2] warning\n[{\"name\":\"a\"}]", 1},
		{"garbage", "not json", 0},
		{"empty output", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parsePM2List([]byte(tc.out)); got != tc.want {
				t.Fatalf("parsePM2List(%q) = %d, want %d", tc.out, got, tc.want)
			}
		})
	}
}
