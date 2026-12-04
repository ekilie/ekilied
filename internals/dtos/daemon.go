package dtos

import "time"

type RegisterRequest struct {
	ServerID     uint         `json:"server_id"`
	Token        string       `json:"token"`
	AgentVersion string       `json:"agent_version"`
	Hostname     string       `json:"hostname,omitempty"`
	OS           string       `json:"os,omitempty"`
	PublicIP     string       `json:"public_ip,omitempty"`
	Arch         string       `json:"arch,omitempty"`
	Capabilities []Capability `json:"capabilities,omitempty"`
}

type RegisterResponse struct {
	AgentID      string `json:"agent_id"`
	SessionToken string `json:"session_token"`
	WsURL        string `json:"ws_url"`
	PollInterval int    `json:"poll_interval"`
}

type Capability struct {
	Name      string `json:"name"`
	Version   string `json:"version,omitempty"`
	Available bool   `json:"available"`
}

type HeartbeatRequest struct {
	AgentID  string           `json:"agent_id"`
	ServerID uint             `json:"server_id"`
	TS       string           `json:"ts,omitempty"`
	Metrics  HeartbeatMetrics `json:"metrics"`
}

type HeartbeatMetrics struct {
	CPUPercent    float64   `json:"cpu_percent"`
	MemoryPercent float64   `json:"memory_percent"`
	DiskPercent   float64   `json:"disk_percent"`
	LoadAvg       []float64 `json:"load_avg,omitempty"`
	// UptimeSeconds is the host's uptime in seconds, not daemon process
	// uptime. When the host uptime cannot be read it falls back to the daemon
	// uptime and UptimeFallback is set.
	UptimeSeconds int64 `json:"uptime_seconds"`
	// AgentUptimeSeconds is how long this daemon process has been running.
	// It resets on every daemon restart or self-update.
	AgentUptimeSeconds int64 `json:"agent_uptime_seconds,omitempty"`
	// UptimeFallback reports that UptimeSeconds is the daemon uptime because
	// the host uptime was unavailable.
	UptimeFallback bool   `json:"uptime_fallback,omitempty"`
	AgentVersion   string `json:"agent_version"`

	// New fields
	CPUCount         int    `json:"cpu_count,omitempty"`
	MemoryTotalBytes uint64 `json:"memory_total_bytes,omitempty"`
	MemoryUsedBytes  uint64 `json:"memory_used_bytes,omitempty"`
	MemoryAvailBytes uint64 `json:"memory_avail_bytes,omitempty"`
	DiskTotalBytes   uint64 `json:"disk_total_bytes,omitempty"`
	DiskUsedBytes    uint64 `json:"disk_used_bytes,omitempty"`
	Hostname         string `json:"hostname,omitempty"`
	Platform         string `json:"platform,omitempty"`
	KernelArch       string `json:"kernel_arch,omitempty"`

	// DNS health from the local resolver check. DNSCheckedAt is empty until
	// the first check completes, which lets the control plane distinguish
	// "not reported" from a failed check.
	DNSOK        bool     `json:"dns_ok"`
	DNSResolvers []string `json:"dns_resolvers,omitempty"`
	DNSCheckedAt string   `json:"dns_checked_at,omitempty"`
	DNSError     string   `json:"dns_error,omitempty"`
	DNSLatencyMS int64    `json:"dns_latency_ms,omitempty"`

	// SSLDomains lists the Let's Encrypt lineages present on the host. It is
	// always sent (empty slice included) so the control plane can tell "no
	// certificates" apart from an older daemon that does not report them.
	SSLDomains []string `json:"ssl_domains"`
}

type HeartbeatResponse struct {
	Status           string `json:"status"`
	ServerStatus     string `json:"server_status"`
	PendingJobsCount int    `json:"pending_jobs_count"`
}

type JobItem struct {
	ID         uint           `json:"id"`
	Type       string         `json:"type"`
	Action     string         `json:"action"`
	Params     map[string]any `json:"params"`
	MaxRetries int            `json:"max_retries"`
	Timeout    int            `json:"timeout"`
}

// JobSummary is the metadata-only response from GET /agents/jobs. Params are
// intentionally absent; the daemon must claim the job to receive them.
type JobSummary struct {
	ID         uint      `json:"id"`
	Type       string    `json:"type"`
	Action     string    `json:"action"`
	CreatedAt  time.Time `json:"created_at"`
	MaxRetries int       `json:"max_retries"`
}

type PollJobsResponse struct {
	Data []JobSummary `json:"data"`
}

type StreamLogsRequest struct {
	Lines []LogLine `json:"lines"`
}

type LogLine struct {
	Stream    string `json:"stream"`
	Line      string `json:"line"`
	Step      string `json:"step,omitempty"`
	Timestamp string `json:"timestamp"`
	Sequence  uint64 `json:"sequence"`
	Level     string `json:"level,omitempty"`
	Source    string `json:"source,omitempty"`
}

type CompleteJobRequest struct {
	Status string `json:"status"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
	Step   string `json:"step,omitempty"`
}
