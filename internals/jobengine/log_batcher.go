package jobengine

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ekilie/ekilied/internals/dtos"
)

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
