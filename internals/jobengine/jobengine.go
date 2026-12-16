// Package jobengine provides the job execution engine for the Ekilie daemon.
// It handles receiving job triggers (via WebSocket or HTTP poll),
// claiming jobs, executing actions, streaming logs, and reporting completion.
package jobengine

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"github.com/ekilie/ekilied/internals/dtos"
	"github.com/ekilie/ekilied/pkg/logging"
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

	actionCtx := &ActionContext{
		Ctx:       jobCtx,
		NotifyCtx: notifyCtx,
		JobID:     jobID,
		Action:    action,
		Params:    params,
		SiteName:  siteName,
		Log:       lb,
		Client:    e.client,
		DeployLk:  e.deployLk,
	}

	var execErr error
	var jobResult any
	if spec, ok := actionRegistry[action]; ok {
		jobResult, execErr = spec.Run(actionCtx)
	} else {
		execErr = fmt.Errorf("unknown action: %s", action)
	}
	if actionCtx.completed {
		// The action reported its own final status. That only happens for
		// self_update, where restart ordering requires reporting before the
		// engine would normally log and complete.
		if execErr != nil {
			log.Warn("job failed after completion report",
				"event", "job_post_complete_failed",
				"job_id", jobID,
				"action", action,
				"error", truncateError(execErr.Error(), maxJobErrorBytes))
		}
		return
	}

	if jobCtx.Err() == context.DeadlineExceeded {
		writeLog("[timeout] job exceeded %s, process group killed", timeout)
		if timeoutProfileFor(action) == timeoutDeploy {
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

	if err := actionCtx.Complete(status, errMsg, jobResult); err != nil {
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
