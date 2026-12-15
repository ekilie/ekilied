// Package jobengine provides the job execution engine for the Ekilie daemon.
// It handles receiving job triggers (via WebSocket or HTTP poll),
// claiming jobs, executing actions, streaming logs, and reporting completion.
package jobengine

import (
	"context"
	"errors"
	"fmt"
	"github.com/ekilie/ekilied/pkg/logging"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ekilie/ekilied/internals/config"
	"github.com/ekilie/ekilied/internals/dnsrepair"
	"github.com/ekilie/ekilied/internals/dtos"
)

var log = logging.For("jobengine")

// DefaultMaxConcurrentJobs limits how many jobs can run simultaneously.
const DefaultMaxConcurrentJobs = 10

// JobClient is the interface the job engine needs to communicate
// with the control plane. Implemented by daemon.WSClient; tests use
// fakeJobClient.
type JobClient interface {
	ClaimJob(ctx context.Context, jobID uint) (*dtos.JobItem, error)
	StreamLogs(ctx context.Context, jobID uint, lines []dtos.LogLine) error
	CompleteJob(ctx context.Context, jobID uint, status, errorMsg, step string, result any) error
}

// ErrJobAlreadyClaimed reports that a job was claimed by another worker
// (HTTP 409 from the claim endpoint). Callers must not execute the job.
var ErrJobAlreadyClaimed = errors.New("job already claimed")

// claimTimeout bounds the claim HTTP call. A claim is one round trip, so a
// job stuck behind this is treated as a transient failure and left for the
// poll loop to redeliver.
var claimTimeout = 10 * time.Second

// defaultJobTimeout is the hard ceiling for a normal job when the control
// plane does not send a smaller value. Deploys get a larger budget because a
// first Docker image build can legitimately take much longer. Variables so
// tests can shorten them.
var defaultJobTimeout = 30 * time.Minute
var defaultDeployTimeout = 90 * time.Minute
var maxDeployTimeout = 180 * time.Minute

// effectiveJobTimeout applies the per-job timeout with the action ceiling. A
// missing or non-positive value uses the action default. Deploys can be
// customized up to maxDeployTimeout.
func effectiveJobTimeout(action string, seconds int) time.Duration {
	defaultTimeout := defaultJobTimeout
	maxTimeout := defaultJobTimeout
	if action == "deploy" {
		defaultTimeout = defaultDeployTimeout
		maxTimeout = maxDeployTimeout
	}
	if seconds <= 0 {
		return defaultTimeout
	}
	timeout := time.Duration(seconds) * time.Second
	if timeout > maxTimeout {
		return maxTimeout
	}
	return timeout
}

// ── Deploy lock (per-site) ──────────────────────────────────────────

// DeployLock ensures only one deploy runs per site at a time.
type DeployLock struct {
	mu     sync.Mutex
	active map[string]uint
}

// NewDeployLock creates a new DeployLock.
func NewDeployLock() *DeployLock {
	return &DeployLock{active: make(map[string]uint)}
}

// TryAcquire attempts to acquire the deploy lock for a site.
// Returns false if a deploy is already in progress for that site.
func (dl *DeployLock) TryAcquire(siteName string, jobID uint) bool {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	if _, exists := dl.active[siteName]; exists {
		return false
	}
	dl.active[siteName] = jobID
	return true
}

// Release releases the deploy lock for a site.
func (dl *DeployLock) Release(siteName string) {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	delete(dl.active, siteName)
}

// ── Log batcher ─────────────────────────────────────────────────────

// finalFlushTimeout bounds the last log delivery in Close.
// It uses a detached context (see Close), so it must stay short to avoid
// stalling job completion or daemon shutdown when the network is gone.
const finalFlushTimeout = 10 * time.Second

// LogBatcher buffers log lines and flushes them to the control plane in batches.
type LogBatcher struct {
	mu         sync.Mutex
	lines      []dtos.LogLine
	jobID      uint
	client     JobClient
	ctx        context.Context
	cancel     context.CancelFunc
	parent     context.Context
	closeOnce  sync.Once
	seq        uint64
	lastAppend time.Time
	startedAt  time.Time
}

// NewLogBatcher creates a new LogBatcher for the given job and starts the flush loop.
func NewLogBatcher(ctx context.Context, jobID uint, client JobClient) *LogBatcher {
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	lb := &LogBatcher{
		lines:      make([]dtos.LogLine, 0, 100),
		jobID:      jobID,
		client:     client,
		ctx:        ctx,
		cancel:     cancel,
		parent:     parent,
		startedAt:  time.Now(),
		lastAppend: time.Now(),
	}
	go lb.flushLoop()
	go lb.heartbeatLoop()
	return lb
}

// Write implements io.Writer for stdout log lines.
func (lb *LogBatcher) Write(p []byte) (int, error) {
	return lb.append("stdout", p)
}

// WriteErr implements writing for stderr log lines.
func (lb *LogBatcher) WriteErr(p []byte) (int, error) {
	return lb.append("stderr", p)
}

// Writef appends a formatted engine-generated line with the given level and
// source. It shares the same sequence counter as Write, WriteErr, and the
// heartbeat lines, so sequences stay strictly increasing across flushes.
func (lb *LogBatcher) Writef(level, source, format string, args ...any) {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	lb.appendLineLocked("stdout", level, source, fmt.Sprintf(format, args...))
}

// nextSeqLocked returns the next strictly increasing sequence number for this
// job. The counter lives on the batcher, not the buffer, so it survives
// flushes. Callers must hold lb.mu.
func (lb *LogBatcher) nextSeqLocked() uint64 {
	lb.seq++
	return lb.seq
}

// appendLineLocked appends one line, assigning it the next sequence number.
// Callers must hold lb.mu.
func (lb *LogBatcher) appendLineLocked(stream, level, source, line string) {
	lb.lines = append(lb.lines, dtos.LogLine{
		Stream:    stream,
		Line:      scrubLogLine(line),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sequence:  lb.nextSeqLocked(),
		Level:     level,
		Source:    source,
	})
}

// flushInterval is how often buffered lines are pushed to the control plane.
// 50ms keeps the terminal feeling live (one to two frames of latency) while
// still batching a burst of output into one HTTP request.
const flushInterval = 50 * time.Millisecond

// bigBatchFlush is the number of buffered lines that triggers an immediate
// flush (no waiting for the next tick) so a fast build does not accumulate
// output faster than the ticker can drain it.
const bigBatchFlush = 32

// append implements io.Writer for stdout and stderr lines. A large burst
// flushes early (no waiting for the next tick) so throughput does not depend
// on the ticker cadence alone.
func (lb *LogBatcher) append(stream string, p []byte) (int, error) {
	lb.mu.Lock()
	level := "info"
	if stream == "stderr" {
		level = "error"
	}
	lb.lastAppend = time.Now()
	for _, line := range splitLines(string(p)) {
		if line == "" {
			continue
		}
		lb.appendLineLocked(stream, level, "job", line)
	}
	if len(lb.lines) < bigBatchFlush {
		n := len(p)
		lb.mu.Unlock()
		return n, nil
	}
	batch := lb.lines
	lb.lines = nil
	lb.mu.Unlock()
	// Flush outside the lock: a slow HTTP round trip must not block writers.
	if err := lb.client.StreamLogs(lb.ctx, lb.jobID, batch); err != nil {
		log.Warn("log flush failed", "event", "log_flush_failed", "error", err)
	}
	return len(p), nil
}

func (lb *LogBatcher) flushLoop() {
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-lb.ctx.Done():
			// Do not flush here: Close performs the final flush with a
			// live (detached) context. Flushing with lb.ctx at this point
			// would fail with context canceled and drop the last batch.
			return
		case <-ticker.C:
			lb.flushNow()
		}
	}
}

// flushNow flushes all buffered log lines to the control plane.
func (lb *LogBatcher) flushNow() {
	lb.flushNowWith(lb.ctx)
}

// flushNowWith flushes all buffered log lines using the given context.
func (lb *LogBatcher) flushNowWith(ctx context.Context) {
	lb.mu.Lock()
	if len(lb.lines) == 0 {
		lb.mu.Unlock()
		return
	}
	batch := lb.lines
	lb.lines = nil
	lb.mu.Unlock()

	if err := lb.client.StreamLogs(ctx, lb.jobID, batch); err != nil {
		log.Warn("log flush failed", "event", "log_flush_failed", "error", err)
	}
}

// heartbeatLoop emits a periodic "still running" line when no real output has
// arrived for 30 seconds.
func (lb *LogBatcher) heartbeatLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-lb.ctx.Done():
			return
		case now := <-ticker.C:
			lb.maybeWriteHeartbeat(now)
		}
	}
}

// maybeWriteHeartbeat appends a "still running" line if there has been no
// output for 30 seconds. Extracted from the loop so tests can drive it
// without waiting for the ticker.
func (lb *LogBatcher) maybeWriteHeartbeat(now time.Time) {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	if now.Sub(lb.lastAppend) < 30*time.Second {
		return
	}
	lb.appendLineLocked("stdout", "debug", "job",
		fmt.Sprintf("[heartbeat] still running (%s)", formatDuration(now.Sub(lb.startedAt))))
	lb.lastAppend = now
}

// Close stops the flush loop and performs a final flush.
// The final flush uses a context detached from cancellation: lb.ctx is about
// to be cancelled, and StreamLogs with a cancelled context would fail
// immediately and drop the last batch. Safe to call multiple times.
func (lb *LogBatcher) Close() {
	lb.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(lb.parent), finalFlushTimeout)
		defer cancel()
		lb.flushNowWith(ctx)
		lb.cancel()
	})
}

// ── Job engine ──────────────────────────────────────────────────────

// JobEngine receives job triggers, claims them from the control plane,
// executes the requested action, and reports results.
type JobEngine struct {
	client     JobClient
	deployLk   *DeployLock
	active     sync.Map      // map[uint]struct{}: tracks actively executing job IDs
	dispatched sync.Map      // map[uint]struct{}: tracks jobs already WS-triggered so poll skips them
	semaphore  chan struct{} // limits concurrent job executions
}

// IsDispatched reports whether a job has already been dispatched (via WS or poll).
func (e *JobEngine) IsDispatched(jobID uint) bool {
	_, loaded := e.dispatched.Load(jobID)
	return loaded
}

// ActiveJobIDs returns the IDs of jobs currently executing, sorted so shutdown
// logs are stable.
func (e *JobEngine) ActiveJobIDs() []uint {
	var ids []uint
	e.active.Range(func(key, _ any) bool {
		if id, ok := key.(uint); ok {
			ids = append(ids, id)
		}
		return true
	})
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (e *JobEngine) markDispatched(jobID uint) bool {
	_, loaded := e.dispatched.LoadOrStore(jobID, struct{}{})
	return !loaded // true if this goroutine was first to mark it
}

func (e *JobEngine) clearDispatched(jobID uint) {
	e.dispatched.Delete(jobID)
}

// NewJobEngine creates a new JobEngine with the given control plane client.
func NewJobEngine(client JobClient) *JobEngine {
	return &JobEngine{
		client:    client,
		deployLk:  NewDeployLock(),
		semaphore: make(chan struct{}, DefaultMaxConcurrentJobs),
	}
}

// claimJob claims the job with a bounded timeout and returns its details.
func (e *JobEngine) claimJob(ctx context.Context, jobID uint) (*dtos.JobItem, error) {
	claimCtx, cancel := context.WithTimeout(ctx, claimTimeout)
	defer cancel()
	return e.client.ClaimJob(claimCtx, jobID)
}

// HandleJobTrigger is the entry point when a job trigger arrives (via WS or poll).
// It atomically claims the job from the control plane and executes it.
func (e *JobEngine) HandleJobTrigger(ctx context.Context, jobID uint) {
	// Mark as dispatched so the poll loop won't also pick it up.
	// If already dispatched (race between WS and poll), skip entirely.
	if !e.markDispatched(jobID) {
		log.Debug("job already dispatched; skipping duplicate trigger", "event", "job_duplicate", "job_id", jobID)
		return
	}

	// Atomically claim the job (marks as accepted on backend) and get full details.
	job, err := e.claimJob(ctx, jobID)
	if err != nil {
		log.Warn("job claim failed", "event", "job_claim_failed", "job_id", jobID, "error", err)
		e.clearDispatched(jobID)
		return
	}

	// job.Params is already a decoded map; pass it through so it is never
	// marshaled and unmarshaled again.
	e.ExecuteWithTimeout(ctx, job.ID, job.Action, job.Params, job.Timeout)
}

// HandleJobTriggerFull is the entry point when a full job payload arrives via
// WS. The job is claimed synchronously before execution, so the backend always
// sees the claim (accepted/running) before completion, even for jobs that
// finish in milliseconds. The already-received action and params are used for
// execution, so the claim response body is not needed.
//
// The caller runs this in a goroutine (the WS dispatcher already does).
func (e *JobEngine) HandleJobTriggerFull(ctx context.Context, jobID uint, action string, params map[string]any) {
	e.HandleJobTriggerFullWithTimeout(ctx, jobID, action, params, 0)
}

// HandleJobTriggerFullWithTimeout is HandleJobTriggerFull with the timeout
// carried by the job_full WebSocket payload.
func (e *JobEngine) HandleJobTriggerFullWithTimeout(ctx context.Context, jobID uint, action string, params map[string]any, timeoutSeconds int) {
	if !e.markDispatched(jobID) {
		log.Debug("job already dispatched; skipping duplicate trigger", "event", "job_duplicate", "job_id", jobID)
		return
	}

	// Claim first: a job another worker owns (409) must not run here, and a
	// transient failure is left for the poll loop to redeliver.
	if _, err := e.claimJob(ctx, jobID); err != nil {
		if errors.Is(err, ErrJobAlreadyClaimed) {
			log.Info("job already claimed by another worker", "event", "job_claim_conflict", "job_id", jobID)
		} else {
			log.Warn("job claim failed; poll will redeliver", "event", "job_claim_failed", "job_id", jobID, "error", err)
		}
		e.clearDispatched(jobID)
		return
	}

	// The received params are already decoded; pass them straight through.
	e.ExecuteWithTimeout(ctx, jobID, action, params, timeoutSeconds)
}

// Execute runs a job action with the default timeout.
func (e *JobEngine) Execute(ctx context.Context, jobID uint, action string, params map[string]any) {
	e.ExecuteWithTimeout(ctx, jobID, action, params, 0)
}

// ExecuteWithTimeout runs a job action with a bounded context. Deploys are
// capped at deployJobTimeout; every other action is capped at
// defaultJobTimeout. A missing value uses the action ceiling.
// Completion reporting uses a context detached from the job deadline so a
// timed-out job can still report why it failed.
func (e *JobEngine) ExecuteWithTimeout(ctx context.Context, jobID uint, action string, params map[string]any, timeoutSeconds int) {
	timeout := effectiveJobTimeout(action, timeoutSeconds)
	jobCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	notifyCtx := context.WithoutCancel(ctx)

	startedAt := time.Now()
	log.Info("job started", "event", "job_start", "job_id", jobID, "action", action, "timeout", timeout)

	// Dedup: skip if this job is already being executed
	if _, loaded := e.active.LoadOrStore(jobID, struct{}{}); loaded {
		log.Debug("job already executing; skipping duplicate", "event", "job_duplicate", "job_id", jobID)
		return
	}
	defer func() {
		e.active.Delete(jobID)
		e.clearDispatched(jobID)
	}()

	// Acquire semaphore slot (blocks if at capacity)
	select {
	case e.semaphore <- struct{}{}:
	case <-jobCtx.Done():
		log.Info("job cancelled while waiting for a slot", "event", "job_cancelled", "job_id", jobID)
		return
	}
	defer func() {
		<-e.semaphore
	}()

	// A panic in any action handler must fail this job, not the daemon: this
	// defer runs before the semaphore release and the active/dispatched
	// cleanup above (defers are LIFO), so the engine stays usable for other
	// jobs. lb is nil until it is created below.
	var lb *LogBatcher
	defer func() {
		if r := recover(); r != nil {
			e.reportJobPanic(notifyCtx, jobID, action, lb, r)
		}
		if lb != nil {
			lb.Close()
		}
	}()

	siteName, _ := params["site_name"].(string)

	lb = NewLogBatcher(ctx, jobID, e.client)

	writeLog := func(format string, args ...any) {
		lb.Writef("info", "system", format, args...)
	}
	writeLog("[timeout] job limit %s", timeout)

	// Reject params that would reach filesystem paths, nginx config
	// filenames, or supervisor program names before any work starts. Path
	// builders validate again defensively.
	if err := validateActionParams(action, params); err != nil {
		writeLog("[error] %v", err)
		lb.flushNow()
		if cerr := e.client.CompleteJob(notifyCtx, jobID, "failed", err.Error(), action, nil); cerr != nil {
			log.Warn("job completion report failed", "event", "job_complete_failed", "job_id", jobID, "error", cerr)
		}
		return
	}

	var execErr error
	var jobResult any

	switch action {
	case "site_create":
		writeLog("[site] creating site %s...", siteName)
		execErr = createSite(jobCtx, lb, siteName, params, writeLog)

	case "site_delete":
		writeLog("[site] deleting site %s...", siteName)
		cleanupSupervisorForSite(siteName)
		stopSiteProcess(jobCtx, siteName, writeLog)
		if err := removeNginxConfig(jobCtx, lb, siteName); err != nil {
			writeLog("[site] warning: could not remove nginx config: %v", err)
		}
		deleteSiteCertificates(jobCtx, stringSliceParam(params["domains"]), writeLog)
		execErr = removeSiteDir(siteName)

	case "site_sync":
		writeLog("[sync] syncing site %s...", siteName)
		execErr = e.syncSite(jobCtx, siteName, params, lb, writeLog)

	case "command":
		writeLog("[command] running on %s...", siteName)
		execErr = runSiteCommand(jobCtx, siteName, params, lb)

	case "install_nginx":
		writeLog("[system] installing nginx...")
		execErr = installNginx(jobCtx, lb)

	case "install_node":
		execErr = installNode(jobCtx, lb, writeLog)

	case "install_bun":
		execErr = installBun(jobCtx, lb, writeLog)

	case "deploy":
		writeLog("[deploy] deploying %s...", siteName)
		execErr = e.runDeployScript(jobCtx, siteName, params, lb, writeLog)

	case "read_env":
		writeLog("[env] reading .env for %s...", siteName)
		content, readErr := readEnvFile(siteName, params)
		if readErr != nil {
			execErr = readErr
		} else {
			writeLog("[env] .env read successfully (%d bytes)", len(content))
			lb.flushNow()
			if err := e.client.CompleteJob(notifyCtx, jobID, "success", "", action, map[string]string{"content": content}); err != nil {
				log.Warn("job completion report failed", "event", "job_complete_failed", "job_id", jobID, "error", err)
			}
			return
		}

	case "write_env":
		writeLog("[env] writing .env for %s...", siteName)
		execErr = writeEnvContent(siteName, params)

	case "update_env":
		execErr = writeEnvFile(siteName, params)

	case "site_raw_nginx":
		rawCfg, _ := params["raw_config"].(string)
		execErr = writeNginxConfig(jobCtx, lb, siteName, rawCfg)

	case "read_nginx_config":
		writeLog("[nginx] reading config for %s...", siteName)
		config, readErr := readNginxConfig(siteName)
		if readErr != nil {
			execErr = readErr
		} else {
			writeLog("[nginx] config read successfully")
			lb.flushNow()
			if err := e.client.CompleteJob(notifyCtx, jobID, "success", "", action, map[string]string{"config": config}); err != nil {
				log.Warn("job completion report failed", "event", "job_complete_failed", "job_id", jobID, "error", err)
			}
			return
		}

	case "ssl_issue":
		domain, _ := params["domain"].(string)
		writeLog("[ssl] issuing certificate for %s...", domain)
		sslResult, sslErr := issueSSL(jobCtx, lb, siteName, params)
		if sslErr != nil {
			execErr = sslErr
			break
		}
		writeLog("[ssl] certificate issued and installed for %s", domain)
		lb.flushNow()
		if err := e.client.CompleteJob(notifyCtx, jobID, "success", "", action, sslResult); err != nil {
			log.Warn("job completion report failed", "event", "job_complete_failed", "job_id", jobID, "error", err)
		}
		return

	case "ssh_key_sync":
		version, keys, parseErr := parseSSHKeySyncParams(params)
		if parseErr != nil {
			execErr = parseErr
			break
		}
		writeLog("[ssh] reconciling %d assigned key(s), version %d...", len(keys), version)
		result, syncErr := managedSSHKeys.Sync(version, keys)
		if syncErr != nil {
			execErr = syncErr
			break
		}
		if result.Stale {
			writeLog("[ssh] ignored stale sync version %d (last applied %d)", version, result.Version)
		} else {
			writeLog("[ssh] applied version %d: %d added, %d removed across %s",
				result.Version, result.Added, result.Removed, strings.Join(result.Accounts, ", "))
		}
		jobResult = result

	case "ssh_key_add":
		// Deprecated compatibility path. The control plane dispatches
		// ssh_key_sync to daemons that support it; older control planes still
		// send one-shot add jobs.
		publicKey, _ := params["public_key"].(string)
		writeLog("[ssh] adding key (legacy action)")
		execErr = managedSSHKeys.Add(publicKey)

	case "ssh_key_remove":
		// Deprecated compatibility path. Removal only touches keys this daemon
		// installed, so a delayed remove cannot delete a manual key or one
		// re-assigned by a newer sync.
		publicKey, _ := params["public_key"].(string)
		writeLog("[ssh] removing key (legacy action)")
		execErr = managedSSHKeys.Remove(publicKey)

	case "system_dns_repair":
		force, _ := params["force"].(bool)
		hosts := stringSliceParam(params["check_hosts"])
		if len(hosts) == 0 {
			hosts = []string{"github.com"}
		}
		writeLog("[dns] checking resolution for %s...", strings.Join(hosts, ", "))
		result, dnsErr := dnsrepair.Repair(jobCtx, force, hosts)
		jobResult = result
		if dnsErr != nil {
			writeLog("[dns] repair failed: %v", dnsErr)
			execErr = dnsErr
			break
		}
		writeLog("[dns] healthy=%t applied=%t resolvers=%s latency=%dms",
			result.Health.OK, result.Applied,
			strings.Join(result.Health.Resolvers, " "), result.Health.LatencyMS)

	case "service_restart":
		service, _ := params["service"].(string)
		writeLog("[service] restarting %s...", service)
		execErr = restartService(jobCtx, lb, jobID, service)

	case "daemon_install_supervisor":
		writeLog("[daemon] installing supervisor...")
		execErr = installSupervisor(jobCtx, lb)

	case "daemon_create":
		name, _ := params["name"].(string)
		command, _ := params["command"].(string)
		scale, _ := params["scale"].(float64)
		if err := createSupervisorConfig(siteName, name, command, int(scale), params); err != nil {
			execErr = err
			break
		}
		jobResult = supervisorProgramResult(siteName, name)

	case "daemon_delete":
		name, _ := params["name"].(string)
		execErr = deleteSupervisorConfig(siteName, name)

	case "daemon_restart":
		name, _ := params["name"].(string)
		if err := restartSupervisorProgram(jobCtx, lb, siteName, name); err != nil {
			execErr = err
			break
		}
		jobResult = supervisorProgramResult(siteName, name)

	case "diagnostics":
		e.runDiagnostics(jobCtx, jobID, action, lb, writeLog)
		return

	case "self_update":
		writeLog("[update] checking for updates...")
		repo := "ekilie/ekilied"
		release, available, err := CheckForUpdate(repo, config.Version)
		if err != nil {
			execErr = fmt.Errorf("check failed: %w", err)
			break
		}
		if !available {
			writeLog("[update] already up to date (current: %s)", config.Version)
			break
		}
		writeLog("[update] found %s (current: %s), downloading...", release.TagName, config.Version)
		if err := SelfUpdate(repo, release); err != nil {
			if errors.Is(err, ErrUpdateInProgress) {
				writeLog("[update] another update is already in progress")
			}
			execErr = err
			break
		}
		// Binary replaced. finishSelfUpdate reports success and restarts so
		// the new binary takes effect. A restart failure is a job failure:
		// the old binary is still running and the update was not applied.
		if err := e.finishSelfUpdate(jobCtx, jobID, action, lb, writeLog); err != nil {
			execErr = err
			break
		}
		return

	case "sshnitch_configure":
		writeLog("[sshnitch] applying configuration...")
		result, ssErr := configureSSHNitch(jobCtx, params, lb)
		if ssErr != nil {
			execErr = ssErr
			break
		}
		writeLog("[sshnitch] configured (version %s, hooks: pam=%t sshrc=%t)",
			result.Status.Version, result.Status.Hooks.PAM, result.Status.Hooks.SSHRC)
		jobResult = result

	case "sshnitch_test":
		writeLog("[sshnitch] sending test notification...")
		result, ssErr := testSSHNitch(jobCtx, lb)
		if ssErr != nil {
			execErr = ssErr
			break
		}
		writeLog("[sshnitch] test notification sent to %s", result.Status.EndpointMasked)
		jobResult = result

	case "sshnitch_update":
		writeLog("[sshnitch] updating binary...")
		result, ssErr := updateSSHNitchBinary(jobCtx, lb)
		if ssErr != nil {
			execErr = ssErr
			break
		}
		if result.Changed {
			writeLog("[sshnitch] updated %s -> %s", result.PreviousVersion, result.Version)
		} else {
			writeLog("[sshnitch] already up to date (%s)", result.Version)
		}
		jobResult = result

	case "sshnitch_status":
		writeLog("[sshnitch] reading status...")
		status := ReadSSHNitchStatus(jobCtx)
		writeLog("[sshnitch] installed=%t configured=%t version=%s", status.Installed, status.Configured, status.Version)
		jobResult = SSHNitchActionResult{Status: status}

	default:
		execErr = fmt.Errorf("unknown action: %s", action)
	}

	if jobCtx.Err() == context.DeadlineExceeded {
		writeLog("[timeout] job exceeded %s, process group killed", timeout)
		if action == "deploy" {
			writeLog("[timeout] deploy exceeded %s; use the registry image deploy template for long Docker builds", timeout)
		}
		log.Warn("job timed out", "event", "job_timeout", "job_id", jobID, "action", action, "timeout", timeout)
		execErr = fmt.Errorf("timeout after %s", timeout)
	}

	status := "success"
	errMsg := ""
	if execErr != nil {
		status = "failed"
		// Backstop: run() already bounds its own error tail, but any other
		// error must not ship megabytes to the control plane either.
		errMsg = truncateError(execErr.Error(), maxJobErrorBytes)
		log.Warn("job failed", "event", "job_failed", "job_id", jobID, "action", action, "error", errMsg)
	}

	writeLog("[complete] %s", status)
	log.Info("job completed",
		"event", "job_complete",
		"job_id", jobID,
		"action", action,
		"status", status,
		"duration_ms", time.Since(startedAt).Milliseconds(),
	)
	lb.flushNow()

	if err := e.client.CompleteJob(notifyCtx, jobID, status, errMsg, action, jobResult); err != nil {
		log.Warn("job completion report failed", "event", "job_complete_failed", "job_id", jobID, "error", err)
	}
}

// reportJobPanic records a recovered panic as a failed job so the control
// plane does not have to wait for a timeout, and so the failure text reaches
// the dashboard. It must never panic itself: it runs while the process is
// already recovering, so any second failure is logged and swallowed.
func (e *JobEngine) reportJobPanic(ctx context.Context, jobID uint, action string, lb *LogBatcher, r any) {
	errMsg := truncateError(fmt.Sprintf("panic: %v", r), maxJobErrorBytes)
	log.Error("job panicked", "event", "job_panic", "job_id", jobID, "action", action, "error", errMsg, "stack", string(debug.Stack()))

	defer func() {
		if r2 := recover(); r2 != nil {
			log.Error("panic reporting failed", "event", "job_panic_report_failed", "job_id", jobID, "error", r2)
		}
	}()

	if lb != nil {
		lb.Writef("error", "system", "[panic] %s", errMsg)
		lb.flushNow()
	}
	if err := e.client.CompleteJob(ctx, jobID, "failed", errMsg, action, nil); err != nil {
		log.Warn("panicked job completion report failed", "event", "job_complete_failed", "job_id", jobID, "error", err)
	}
}

// runDeployScript performs the full deploy workflow: acquire lock, clone/pull repo,
// copy env.example, write .env, write deploy script, and run it.
func (e *JobEngine) runDeployScript(ctx context.Context, siteName string, params map[string]any, lb *LogBatcher, logf func(string, ...any)) error {
	if !e.deployLk.TryAcquire(siteName, 0) {
		return fmt.Errorf("deploy already in progress for site: %s", siteName)
	}
	defer e.deployLk.Release(siteName)

	dir, err := siteDirPath(siteName)
	if err != nil {
		return err
	}
	repoDir, err := siteRepoPath(siteName)
	if err != nil {
		return err
	}
	os.MkdirAll(dir, 0755)

	// Put routing back when the vhost disappeared, before the script runs.
	ensureDeployVhost(ctx, siteName, params, lb, logf)

	deployScript, _ := params["deploy_script"].(string)
	repoURL, _ := params["repository"].(string)
	branch, _ := params["branch"].(string)
	gitToken, _ := params["git_token"].(string)
	commitSHA, _ := params["commit_sha"].(string)

	if deployScript == "" {
		return fmt.Errorf("no deploy script provided")
	}

	// Clone or pull repository first so repo/ directory exists
	if repoURL != "" {
		logf("[deploy] phase=clone %s [%s]", repoURL, orDefaultStr(branch, "main"))
		if err := cloneRepo(ctx, repoDir, repoURL, branch, gitToken, commitSHA, lb); err != nil {
			return fmt.Errorf("git: %w", err)
		}
		logf("[deploy] cloned successfully")

		// Copy env.example to .env as a starting point (if .env doesn't already exist)
		envExamplePath := filepath.Join(repoDir, "env.example")
		envPath := filepath.Join(repoDir, ".env")
		if _, err := os.Stat(envExamplePath); err == nil {
			if _, err := os.Stat(envPath); os.IsNotExist(err) {
				logf("[deploy] copying env.example to .env...")
				if data, readErr := os.ReadFile(envExamplePath); readErr == nil {
					if writeErr := writeSecretFile(envPath, data); writeErr != nil {
						return fmt.Errorf("copy env.example: %w", writeErr)
					}
				}
			}
		}
	}

	// Write .env from control plane params
	logf("[deploy] phase=env")
	if err := writeEnvFile(siteName, params); err != nil {
		return fmt.Errorf("write env: %w", err)
	}

	// Write deploy script to file. It can embed tokens, so it is 0700.
	logf("[deploy] phase=prepare-script")
	scriptPath := filepath.Join(dir, ".ekilie-deploy")
	if err := writeExecutableFile(scriptPath, []byte(deployScript)); err != nil {
		return fmt.Errorf("write deploy script: %w", err)
	}

	// Run the deploy script from repo root
	logf("[deploy] phase=run-script")
	workDir := repoDir
	if _, err := os.Stat(workDir); os.IsNotExist(err) {
		workDir = dir
	}
	cmd := exec.CommandContext(ctx, "/bin/bash", scriptPath)
	prepareCommand(cmd)
	cmd.Dir = workDir
	// Deploy scripts get the site .env plus PORT, SITE_NAME and HOME so builds
	// and apps that read the environment work without sourcing .env by hand.
	cmd.Env = siteRuntimeEnv(siteName, params)
	cmd.Stdout = lb
	cmd.Stderr = lb

	if err := cmd.Run(); err != nil {
		return err
	}

	// Exit code 0 is not proof the site is up: pm2 start reports success for an
	// app that crashes on boot, and a typo can leave nothing listening while
	// the deploy looks green. Verify the port the vhost proxies to before
	// reporting success.
	if err := verifyDeployedApp(ctx, params, lb); err != nil {
		return fmt.Errorf("post-deploy check: %w", err)
	}
	// Persist the running process list and the pm2 boot unit so sites come back
	// after a reboot. Only after a healthy deploy: saving a crash loop would
	// resurrect a broken release at boot.
	persistPM2State(ctx, logf)
	logf("[deploy] app is accepting connections on the site port")
	return nil
}
