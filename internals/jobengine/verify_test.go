package jobengine

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func withShortVerifyWindow(t *testing.T, timeout, interval time.Duration) {
	t.Helper()
	prevTimeout, prevInterval := deployVerifyTimeout, deployVerifyInterval
	deployVerifyTimeout, deployVerifyInterval = timeout, interval
	t.Cleanup(func() {
		deployVerifyTimeout, deployVerifyInterval = prevTimeout, prevInterval
	})
}

func TestDeployAppPort(t *testing.T) {
	tests := []struct {
		name   string
		params map[string]any
		want   int
		needed bool
	}{
		{"static site needs no process", map[string]any{"static": true, "port": float64(4100)}, 0, false},
		{"json float port", map[string]any{"port": float64(4100)}, 4100, true},
		{"int port from tests", map[string]any{"port": 4100}, 4100, true},
		{"missing port uses vhost default", map[string]any{}, defaultAppPort, true},
		{"zero port uses vhost default", map[string]any{"port": float64(0)}, defaultAppPort, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port, needed := deployAppPort(tt.params)
			if port != tt.want || needed != tt.needed {
				t.Fatalf("deployAppPort(%v) = (%d, %v), want (%d, %v)", tt.params, port, needed, tt.want, tt.needed)
			}
		})
	}
}

func TestVerifySiteAppRunningSucceeds(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port

	withShortVerifyWindow(t, 2*time.Second, 50*time.Millisecond)
	var out strings.Builder
	if err := verifySiteAppRunning(context.Background(), port, &out); err != nil {
		t.Fatalf("verifySiteAppRunning(%d) = %v, want nil (output: %s)", port, err, out.String())
	}
	if !strings.Contains(out.String(), "accepting connections") {
		t.Errorf("output missing success line: %s", out.String())
	}
}

func TestVerifySiteAppRunningFailsWhenNothingListens(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close() // free the port so nothing accepts connections

	withShortVerifyWindow(t, 300*time.Millisecond, 50*time.Millisecond)
	var out strings.Builder
	err = verifySiteAppRunning(context.Background(), port, &out)
	if err == nil {
		t.Fatalf("verifySiteAppRunning(%d) = nil, want a failure", port)
	}
	want := fmt.Sprintf("port %d", port)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not mention %q", err, want)
	}
	if !strings.Contains(err.Error(), "not serving") {
		t.Errorf("error should explain that the app is not serving: %q", err)
	}
}

func TestVerifySiteAppRunningHonoursContext(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	withShortVerifyWindow(t, 10*time.Second, 50*time.Millisecond)
	if err := verifySiteAppRunning(ctx, port, &strings.Builder{}); err == nil {
		t.Fatal("expected cancellation error")
	}
}

func TestVerifyDeployedAppSkipsStatic(t *testing.T) {
	withShortVerifyWindow(t, 100*time.Millisecond, 10*time.Millisecond)
	if err := verifyDeployedApp(context.Background(), map[string]any{"static": true}, &strings.Builder{}); err != nil {
		t.Fatalf("static site must not be verified: %v", err)
	}
}
