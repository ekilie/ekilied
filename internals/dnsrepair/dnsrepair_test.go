package dnsrepair

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type lookupFunc func(context.Context, string) ([]string, error)
type probeFunc func(context.Context, string, string) (time.Duration, error)
type commandFunc func(context.Context, string, ...string) (string, error)
type readFunc func(string) ([]byte, error)
type writeFunc func(string, []byte, os.FileMode) error
type removeFunc func(string) error
type ifaceFunc func() string

func stubDNS(
	t *testing.T,
	lookup lookupFunc,
	probe probeFunc,
	command commandFunc,
	read readFunc,
	write writeFunc,
	remove removeFunc,
	iface ifaceFunc,
) {
	t.Helper()
	oldLookup, oldProbe, oldCommand := lookupHost, probeResolver, runCommand
	oldRead, oldWrite, oldRemove, oldIface := readFile, writeFile, removeFile, defaultIface
	if lookup != nil {
		lookupHost = lookup
	}
	if probe != nil {
		probeResolver = probe
	}
	if command != nil {
		runCommand = command
	}
	if read != nil {
		readFile = read
	}
	if write != nil {
		writeFile = write
	}
	if remove != nil {
		removeFile = remove
	}
	if iface != nil {
		defaultIface = iface
	}
	t.Cleanup(func() {
		lookupHost, probeResolver, runCommand = oldLookup, oldProbe, oldCommand
		readFile, writeFile, removeFile, defaultIface = oldRead, oldWrite, oldRemove, oldIface
	})
}

func TestCheckReportsHealthyAndResolverList(t *testing.T) {
	stubDNS(t,
		func(context.Context, string) ([]string, error) { return []string{"1.2.3.4"}, nil },
		nil,
		func(_ context.Context, name string, args ...string) (string, error) {
			if name == "resolvectl" && len(args) > 0 && args[0] == "dns" {
				return "Link 2 (eth0): 195.179.224.53 209.126.15.53", nil
			}
			return "", nil
		},
		nil, nil, nil, nil,
	)
	health := Check(context.Background(), []string{"github.com", "engine.ekilie.cloud"}, time.Second)
	if !health.OK {
		t.Fatalf("health = %+v, want OK", health)
	}
	if len(health.Resolvers) != 2 || health.Resolvers[0] != "195.179.224.53" {
		t.Fatalf("resolvers = %v", health.Resolvers)
	}
}

func TestCheckReportsFailure(t *testing.T) {
	stubDNS(t,
		func(context.Context, string) ([]string, error) { return nil, errors.New("i/o timeout") },
		nil,
		func(context.Context, string, ...string) (string, error) { return "", nil },
		nil, nil, nil, nil,
	)
	health := Check(context.Background(), []string{"github.com"}, time.Second)
	if health.OK || !strings.Contains(health.Error, "github.com") {
		t.Fatalf("health = %+v, want failure", health)
	}
}

func TestRepairLeavesHealthyDNSAlone(t *testing.T) {
	writes := 0
	stubDNS(t,
		func(context.Context, string) ([]string, error) { return []string{"1.2.3.4"}, nil },
		func(context.Context, string, string) (time.Duration, error) {
			t.Fatal("probe must not run for healthy DNS")
			return 0, nil
		},
		func(_ context.Context, name string, args ...string) (string, error) {
			if name == "resolvectl" && len(args) > 0 && args[0] == "dns" {
				return "Link 2 (eth0): 1.1.1.1", nil
			}
			return "", nil
		},
		nil,
		func(string, []byte, os.FileMode) error { writes++; return nil },
		nil,
		func() string {
			t.Fatal("interface lookup must not run for healthy DNS")
			return ""
		},
	)
	result, err := Repair(context.Background(), false, []string{"github.com"})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if result.Applied || writes != 0 || !result.Health.OK {
		t.Fatalf("result = %+v writes=%d, want untouched healthy DNS", result, writes)
	}
}

func TestRepairAppliesReachableResolverSubset(t *testing.T) {
	var lookups atomic.Int32
	writes := make([]string, 0, 1)
	commands := make([]string, 0, 8)
	stubDNS(t,
		func(context.Context, string) ([]string, error) {
			if lookups.Add(1) == 1 {
				return nil, errors.New("provider resolver timeout")
			}
			return []string{"1.2.3.4"}, nil
		},
		func(_ context.Context, resolver, _ string) (time.Duration, error) {
			if resolver == "9.9.9.9" {
				return 0, errors.New("timeout")
			}
			return 25 * time.Millisecond, nil
		},
		func(_ context.Context, name string, args ...string) (string, error) {
			commands = append(commands, name+" "+strings.Join(args, " "))
			if name == "resolvectl" && len(args) > 0 && args[0] == "dns" {
				return "Link 2 (eth0): 195.179.224.53 209.126.15.53", nil
			}
			return "", nil
		},
		func(string) ([]byte, error) { return nil, os.ErrNotExist },
		func(_ string, data []byte, _ os.FileMode) error {
			writes = append(writes, string(data))
			return nil
		},
		nil,
		func() string { return "eth0" },
	)
	result, err := Repair(context.Background(), false, []string{"github.com"})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if !result.Applied || !result.Changed || !result.Health.OK {
		t.Fatalf("result = %+v", result)
	}
	if len(writes) != 1 {
		t.Fatalf("writes = %d, want 1", len(writes))
	}
	if !strings.Contains(writes[0], "DNS=1.1.1.1 195.179.224.53 209.126.15.53 8.8.8.8") || strings.Contains(writes[0], "9.9.9.9") {
		t.Fatalf("config = %q, want the reachable configured and public resolvers", writes[0])
	}
	joined := strings.Join(commands, "\n")
	for _, want := range []string{"systemctl restart systemd-resolved", "resolvectl flush-caches", "resolvectl dns eth0 1.1.1.1 195.179.224.53 209.126.15.53 8.8.8.8"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("commands missing %q:\n%s", want, joined)
		}
	}
}

func TestRepairKeepsConfigWhenNoPublicResolverAnswers(t *testing.T) {
	writes := 0
	stubDNS(t,
		func(context.Context, string) ([]string, error) { return nil, errors.New("broken") },
		func(context.Context, string, string) (time.Duration, error) { return 0, errors.New("timeout") },
		func(context.Context, string, ...string) (string, error) { return "", nil },
		func(string) ([]byte, error) { return []byte("[Resolve]\nDNS=10.0.0.53\n"), nil },
		func(string, []byte, os.FileMode) error { writes++; return nil },
		nil,
		func() string { return "eth0" },
	)
	result, err := Repair(context.Background(), false, []string{"github.com"})
	if err == nil {
		t.Fatal("expected repair to fail when no resolver answers")
	}
	if writes != 0 || result.Applied {
		t.Fatalf("writes=%d result=%+v, want existing config preserved", writes, result)
	}
}

func TestRepairForceAppliesWhenHealthy(t *testing.T) {
	writes := 0
	stubDNS(t,
		func(context.Context, string) ([]string, error) { return []string{"1.2.3.4"}, nil },
		func(context.Context, string, string) (time.Duration, error) { return 10 * time.Millisecond, nil },
		func(_ context.Context, name string, args ...string) (string, error) {
			if name == "resolvectl" && len(args) > 0 && args[0] == "dns" {
				return "Link 2 (eth0): 1.1.1.1", nil
			}
			return "", nil
		},
		func(string) ([]byte, error) { return nil, os.ErrNotExist },
		func(string, []byte, os.FileMode) error { writes++; return nil },
		nil,
		func() string { return "eth0" },
	)
	result, err := Repair(context.Background(), true, []string{"github.com"})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if !result.Applied || writes != 1 {
		t.Fatalf("result=%+v writes=%d, want forced apply", result, writes)
	}
}

func TestRepairRestoresPreviousConfigWhenVerificationFails(t *testing.T) {
	oldStatic := applyStaticFallback
	applyStaticFallback = func(context.Context, []string) error { return errors.New("static fallback disabled") }
	t.Cleanup(func() { applyStaticFallback = oldStatic })

	var lookups atomic.Int32
	writes := make([]string, 0, 2)
	removes := 0
	oldConfig := "[Resolve]\nDNS=10.0.0.53\n"
	stubDNS(t,
		func(context.Context, string) ([]string, error) {
			lookups.Add(1)
			return nil, errors.New("still broken")
		},
		func(context.Context, string, string) (time.Duration, error) { return 10 * time.Millisecond, nil },
		func(_ context.Context, name string, args ...string) (string, error) {
			if name == "resolvectl" && len(args) > 0 && args[0] == "dns" {
				return "Link 2 (eth0): 10.0.0.53", nil
			}
			return "", nil
		},
		func(string) ([]byte, error) { return []byte(oldConfig), nil },
		func(_ string, data []byte, _ os.FileMode) error {
			writes = append(writes, string(data))
			return nil
		},
		func(string) error { removes++; return nil },
		func() string { return "eth0" },
	)
	result, err := Repair(context.Background(), false, []string{"github.com"})
	if err == nil {
		t.Fatal("expected verification failure")
	}
	if result.Applied {
		t.Fatalf("result = %+v, want applied=false after rollback", result)
	}
	if len(writes) != 2 || writes[1] != oldConfig || removes != 1 {
		t.Fatalf("writes=%v removes=%d, want old config restored", writes, removes)
	}
}

func TestDefaultHostsIncludesControlPlane(t *testing.T) {
	hosts := DefaultHosts("https://engine.ekilie.cloud/api/v1")
	if len(hosts) != 2 || hosts[0] != "github.com" || hosts[1] != "engine.ekilie.cloud" {
		t.Fatalf("hosts = %v", hosts)
	}
}

func TestParseResolvectlDNS(t *testing.T) {
	got := parseResolvectlDNS("Global:\nLink 2 (eth0): 1.1.1.1 8.8.8.8\nLink 3 (docker0):")
	if len(got) != 2 || got[0] != "1.1.1.1" || got[1] != "8.8.8.8" {
		t.Fatalf("parsed = %v", got)
	}
}

func TestRepairUsesProviderResolversWhenPublicDNSIsBlocked(t *testing.T) {
	var lookups atomic.Int32
	var wrote string
	stubDNS(t,
		func(context.Context, string) ([]string, error) {
			if lookups.Add(1) < 3 {
				return nil, errors.New("127.0.0.53: i/o timeout")
			}
			return []string{"1.2.3.4"}, nil
		},
		func(_ context.Context, resolver, _ string) (time.Duration, error) {
			switch resolver {
			case "195.179.224.53", "209.126.15.53":
				return 15 * time.Millisecond, nil
			default:
				return 0, errors.New("public DNS blocked")
			}
		},
		func(_ context.Context, name string, args ...string) (string, error) {
			if name == "resolvectl" && len(args) > 0 && args[0] == "dns" {
				return "Link 2 (eth0): 195.179.224.53 209.126.15.53", nil
			}
			return "", nil
		},
		func(string) ([]byte, error) { return nil, os.ErrNotExist },
		func(_ string, data []byte, _ os.FileMode) error {
			wrote = string(data)
			return nil
		},
		nil,
		func() string { return "eth0" },
	)
	result, err := Repair(context.Background(), false, []string{"github.com"})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if !result.Applied || !result.Health.OK {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(wrote, "DNS=195.179.224.53 209.126.15.53") || strings.Contains(wrote, "1.1.1.1") {
		t.Fatalf("config = %q, want only the provider resolvers", wrote)
	}
}

func TestRepairRestartsWedgedStub(t *testing.T) {
	var lookups atomic.Int32
	var commands []string
	stubDNS(t,
		func(context.Context, string) ([]string, error) {
			if lookups.Add(1) == 1 {
				return nil, errors.New("lookup github.com on 127.0.0.53:53: dial udp 127.0.0.53:53: i/o timeout")
			}
			return []string{"1.2.3.4"}, nil
		},
		func(context.Context, string, string) (time.Duration, error) {
			t.Fatal("probe must not run after the stub recovers")
			return 0, nil
		},
		func(_ context.Context, name string, args ...string) (string, error) {
			commands = append(commands, name+" "+strings.Join(args, " "))
			return "", nil
		},
		nil, nil, nil,
		func() string {
			t.Fatal("interface lookup must not run after the stub recovers")
			return ""
		},
	)
	result, err := Repair(context.Background(), false, []string{"github.com"})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if !result.Applied || !result.Health.OK {
		t.Fatalf("result = %+v, want recovered health", result)
	}
	if !strings.Contains(strings.Join(commands, "\n"), "systemctl restart systemd-resolved") {
		t.Fatalf("commands = %v, want a systemd-resolved restart", commands)
	}
}

func TestRepairFallsBackToStaticResolvConf(t *testing.T) {
	oldStatic := applyStaticFallback
	called := false
	applyStaticFallback = func(_ context.Context, resolvers []string) error {
		called = true
		if len(resolvers) == 0 {
			t.Fatal("static fallback received no resolvers")
		}
		return nil
	}
	t.Cleanup(func() { applyStaticFallback = oldStatic })

	var lookups atomic.Int32
	stubDNS(t,
		func(context.Context, string) ([]string, error) {
			if lookups.Add(1) < 3 {
				return nil, errors.New("still broken")
			}
			return []string{"1.2.3.4"}, nil
		},
		func(context.Context, string, string) (time.Duration, error) { return 10 * time.Millisecond, nil },
		func(context.Context, string, ...string) (string, error) { return "", nil },
		func(string) ([]byte, error) { return nil, os.ErrNotExist },
		func(string, []byte, os.FileMode) error { return nil },
		nil,
		func() string { return "eth0" },
	)
	result, err := Repair(context.Background(), false, []string{"github.com"})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if !called || !result.Applied || !result.Health.OK {
		t.Fatalf("called=%v result=%+v, want static fallback recovery", called, result)
	}
}
