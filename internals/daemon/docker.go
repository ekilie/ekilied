package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ekilie/ekilied/pkg/logging"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

var dockerLog = logging.For("docker")

// dockerService is the subset of DockerService used by the WS client.
// Extracted as an interface so tests can substitute a fake without a Docker
// daemon.
type dockerService interface {
	ListContainers(ctx context.Context) ([]container.Summary, error)
	StreamLogs(ctx context.Context, containerName string, tail int, logCh chan<- string) error
	Close() error
}

type DockerService struct {
	cli    *client.Client
	daemon *Ekilied
}

func NewDockerService(daemon *Ekilied) (*DockerService, error) {
	cli, err := client.NewClientWithOpts(
		client.WithHost("unix:///var/run/docker.sock"),
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &DockerService{cli: cli, daemon: daemon}, nil
}

func (s *DockerService) ListContainers(ctx context.Context) ([]container.Summary, error) {
	result, err := s.cli.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return nil, err
	}
	return result.Items, nil
}

func (s *DockerService) StreamLogs(ctx context.Context, containerName string, tail int, logCh chan<- string) error {
	options := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
		Timestamps: false,
		Tail:       fmt.Sprintf("%d", tail),
	}

	reader, err := s.cli.ContainerLogs(ctx, containerName, options)
	if err != nil {
		return fmt.Errorf("container logs: %w", err)
	}
	defer reader.Close()

	_, err = stdcopy.StdCopy(
		&logWriter{name: containerName, stream: "stdout", ch: logCh},
		&logWriter{name: containerName, stream: "stderr", ch: logCh},
		reader,
	)
	return err
}

func (s *DockerService) Close() error {
	return s.cli.Close()
}

type logWriter struct {
	name   string
	stream string
	ch     chan<- string
}

func (w *logWriter) Write(p []byte) (int, error) {
	line := string(p)
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
	}
	if line != "" {
		select {
		case w.ch <- line:
		default:
			dockerLog.Println("docker log channel full, dropping line")
		}
	}
	return len(p), nil
}

type containerInfo struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Image  string   `json:"image"`
	State  string   `json:"state"`
	Status string   `json:"status"`
	Ports  []string `json:"ports,omitempty"`
	Uptime string   `json:"uptime,omitempty"`
}

func containerToInfo(c container.Summary) containerInfo {
	ports := make([]string, 0, len(c.Ports))
	for _, p := range c.Ports {
		if p.PublicPort > 0 {
			ports = append(ports, fmt.Sprintf("%s:%d->%d/%s", p.IP, p.PublicPort, p.PrivatePort, p.Type))
		} else {
			ports = append(ports, fmt.Sprintf("%d/%s", p.PrivatePort, p.Type))
		}
	}
	// Docker normally returns a name and a 64-char ID, but not always:
	// containers in certain states, mock drivers, and podman-compat shims can
	// return an empty Names slice or a short ID. Never index blindly here.
	name := ""
	if len(c.Names) > 0 {
		name = strings.TrimPrefix(c.Names[0], "/")
	}
	id := c.ID
	if len(id) > 12 {
		id = id[:12]
	}
	uptime := ""
	if c.State == container.StateRunning && c.Created > 0 {
		uptime = time.Since(time.Unix(c.Created, 0)).Round(time.Second).String()
	}
	return containerInfo{
		ID:     id,
		Name:   name,
		Image:  c.Image,
		State:  string(c.State),
		Status: c.Status,
		Ports:  ports,
		Uptime: uptime,
	}
}
