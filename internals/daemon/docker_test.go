package daemon

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Regression test for ekilie/ekilied#6: Docker can return containers with an
// empty Names slice or a short ID, and indexing blindly killed the daemon.
func TestContainerToInfoEdgeCases(t *testing.T) {
	cases := []struct {
		name     string
		in       container.Summary
		wantID   string
		wantName string
		wantPort string
		wantUp   bool
	}{
		{
			name:     "empty names slice",
			in:       container.Summary{ID: "abcdef1234567890"},
			wantID:   "abcdef123456",
			wantName: "",
		},
		{
			name:     "short id",
			in:       container.Summary{ID: "abc", Names: []string{"/web"}},
			wantID:   "abc",
			wantName: "web",
		},
		{
			name:     "name without slash",
			in:       container.Summary{ID: "0123456789ab", Names: []string{"plain"}},
			wantID:   "0123456789ab",
			wantName: "plain",
		},
		{
			name:     "exactly twelve char id",
			in:       container.Summary{ID: "123456789012", Names: []string{"/a"}},
			wantID:   "123456789012",
			wantName: "a",
		},
		{
			name:     "nil ports",
			in:       container.Summary{ID: "abcdef123456", Names: []string{"/web"}, Ports: nil},
			wantID:   "abcdef123456",
			wantName: "web",
		},
		{
			name: "published port",
			in: container.Summary{
				ID: "abcdef123456", Names: []string{"/web"},
				Ports: []container.PortSummary{{IP: netip.MustParseAddr("0.0.0.0"), PublicPort: 8080, PrivatePort: 80, Type: "tcp"}},
			},
			wantID:   "abcdef123456",
			wantName: "web",
			wantPort: "0.0.0.0:8080->80/tcp",
		},
		{
			name: "private port only",
			in: container.Summary{
				ID: "abcdef123456", Names: []string{"/db"},
				Ports: []container.PortSummary{{PrivatePort: 5432, Type: "tcp"}},
			},
			wantID:   "abcdef123456",
			wantName: "db",
			wantPort: "5432/tcp",
		},
		{
			name: "running container has uptime",
			in: container.Summary{
				ID: "abcdef123456", Names: []string{"/web"},
				State: "running", Created: time.Now().Add(-2 * time.Minute).Unix(),
			},
			wantID:   "abcdef123456",
			wantName: "web",
			wantUp:   true,
		},
		{
			name:     "empty container",
			in:       container.Summary{},
			wantID:   "",
			wantName: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := containerToInfo(tc.in)
			if got.ID != tc.wantID {
				t.Errorf("ID = %q, want %q", got.ID, tc.wantID)
			}
			if got.Name != tc.wantName {
				t.Errorf("Name = %q, want %q", got.Name, tc.wantName)
			}
			if tc.wantPort == "" {
				if len(got.Ports) != 0 {
					t.Errorf("Ports = %v, want none", got.Ports)
				}
			} else if len(got.Ports) != 1 || got.Ports[0] != tc.wantPort {
				t.Errorf("Ports = %v, want [%q]", got.Ports, tc.wantPort)
			}
			if tc.wantUp && got.Uptime == "" {
				t.Error("Uptime = empty, want a duration for a running container")
			}
		})
	}
}

// FuzzContainerToInfo makes sure no combination of ID and name can panic the
// container conversion.
func FuzzContainerToInfo(f *testing.F) {
	f.Add("abcdef1234567890", "/web")
	f.Add("", "")
	f.Add("abc", "plain")
	f.Add("short", "////")

	f.Fuzz(func(t *testing.T, id, name string) {
		c := container.Summary{ID: id}
		if name != "" {
			c.Names = []string{name}
		}
		_ = containerToInfo(c)
	})
}

// These tests exercise the real moby client against a stub Engine API, so the
// list and log paths are covered in CI even when no Docker daemon is present.
func TestDockerServiceListContainers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.51/containers/json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"Id":"abcdef1234567890","Names":["/web"],"Image":"nginx:latest","State":"running","Status":"Up 2 minutes","Created":1,"Ports":[{"IP":"0.0.0.0","PrivatePort":80,"PublicPort":8080,"Type":"tcp"}]}]`)
	}))
	defer srv.Close()

	cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.51"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	svc := &DockerService{cli: cli}

	got, err := svc.ListContainers(context.Background())
	if err != nil {
		t.Fatalf("ListContainers: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("containers = %d, want 1", len(got))
	}
	info := containerToInfo(got[0])
	if info.ID != "abcdef123456" || info.Name != "web" || info.Image != "nginx:latest" {
		t.Fatalf("info = %+v", info)
	}
	if len(info.Ports) != 1 || info.Ports[0] != "0.0.0.0:8080->80/tcp" {
		t.Fatalf("ports = %v", info.Ports)
	}
}

func TestDockerServiceStreamLogsDemultiplexes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.51/containers/web/logs" {
			http.NotFound(w, r)
			return
		}
		writeDockerLogFrame(t, w, stdcopy.Stdout, "hello from stdout\n")
		writeDockerLogFrame(t, w, stdcopy.Stderr, "hello from stderr\n")
	}))
	defer srv.Close()

	cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.51"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	svc := &DockerService{cli: cli}

	lines := make(chan string, 4)
	if err := svc.StreamLogs(context.Background(), "web", 10, lines); err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	close(lines)
	var got []string
	for line := range lines {
		got = append(got, line)
	}
	if len(got) != 2 || got[0] != "hello from stdout" || got[1] != "hello from stderr" {
		t.Fatalf("lines = %v", got)
	}
}

func writeDockerLogFrame(t *testing.T, w io.Writer, stream stdcopy.StdType, payload string) {
	t.Helper()
	header := make([]byte, 8)
	header[0] = byte(stream)
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	if _, err := w.Write(header); err != nil {
		t.Fatalf("write frame header: %v", err)
	}
	if _, err := io.WriteString(w, payload); err != nil {
		t.Fatalf("write frame payload: %v", err)
	}
}
