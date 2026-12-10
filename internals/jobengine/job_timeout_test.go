package jobengine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ekilie/ekilied/internals/dtos"
)

func TestEffectiveJobTimeout(t *testing.T) {
	oldCap, oldDeploy, oldMax := defaultJobTimeout, defaultDeployTimeout, maxDeployTimeout
	defaultJobTimeout = 30 * time.Minute
	defaultDeployTimeout = 90 * time.Minute
	maxDeployTimeout = 180 * time.Minute
	t.Cleanup(func() { defaultJobTimeout, defaultDeployTimeout, maxDeployTimeout = oldCap, oldDeploy, oldMax })

	cases := []struct {
		action  string
		seconds int
		want    time.Duration
	}{
		{action: "command", seconds: 0, want: 30 * time.Minute},
		{action: "command", seconds: -5, want: 30 * time.Minute},
		{action: "command", seconds: 60, want: time.Minute},
		{action: "command", seconds: 7200, want: 30 * time.Minute},
		{action: "deploy", seconds: 0, want: 90 * time.Minute},
		{action: "deploy", seconds: 3600, want: time.Hour},
		{action: "deploy", seconds: 7200, want: 2 * time.Hour},
		{action: "deploy", seconds: 14400, want: 3 * time.Hour},
	}
	for _, tc := range cases {
		if got := effectiveJobTimeout(tc.action, tc.seconds); got != tc.want {
			t.Errorf("effectiveJobTimeout(%s, %d) = %s, want %s", tc.action, tc.seconds, got, tc.want)
		}
	}
}

// Acceptance test for ekilie/ekilied#27: a hung command job must fail at the
// configured timeout, report it, and release its semaphore slot so the next
// job runs.
func TestExecuteWithTimeoutKillsHungCommandAndReleasesSlot(t *testing.T) {
	oldRoot := sitesRoot
	sitesRoot = t.TempDir()
	t.Cleanup(func() { sitesRoot = oldRoot })

	client := &fakeJobClient{}
	e := NewJobEngine(client)

	started := time.Now()
	e.ExecuteWithTimeout(context.Background(), 200, "command", map[string]any{
		"site_name": "demo",
		"command":   "sleep 30",
	}, 1)
	elapsed := time.Since(started)
	if elapsed > 5*time.Second {
		t.Fatalf("timed out job took %s, want about 1s", elapsed)
	}

	var completion *completedCall
	for _, c := range client.allCompletions() {
		if c.jobID == 200 {
			cc := c
			completion = &cc
		}
	}
	if completion == nil {
		t.Fatal("timed out job was never completed")
	}
	if completion.status != "failed" {
		t.Fatalf("status = %q, want failed", completion.status)
	}
	if completion.errMsg != "timeout after 1s" {
		t.Fatalf("error = %q, want timeout after 1s", completion.errMsg)
	}

	var logs strings.Builder
	client.mu.Lock()
	for _, batch := range client.batches {
		for _, line := range batch {
			logs.WriteString(line.Line)
			logs.WriteByte('\n')
		}
	}
	client.mu.Unlock()
	if !strings.Contains(logs.String(), "[timeout] job limit 1s") {
		t.Fatalf("logs missing the timeout limit:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "[timeout] job exceeded 1s") {
		t.Fatalf("logs missing the timeout failure:\n%s", logs.String())
	}

	// The semaphore must be free: a second job has to execute immediately.
	e.Execute(context.Background(), 201, "unknown_test_action", nil)
	found := false
	for _, c := range client.allCompletions() {
		if c.jobID == 201 {
			found = true
		}
	}
	if !found {
		t.Fatal("next job did not run; the semaphore slot was not released")
	}
}

// The claim path must pass JobItem.Timeout through to the executor.
func TestHandleJobTriggerHonorsJobTimeout(t *testing.T) {
	oldRoot := sitesRoot
	sitesRoot = t.TempDir()
	t.Cleanup(func() { sitesRoot = oldRoot })

	client := &fakeJobClient{claimJob: &dtos.JobItem{
		ID:      202,
		Action:  "command",
		Timeout: 1,
		Params: map[string]any{
			"site_name": "demo",
			"command":   "sleep 30",
		},
	}}
	e := NewJobEngine(client)

	started := time.Now()
	e.HandleJobTrigger(context.Background(), 202)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("timed out job took %s, want about 1s", elapsed)
	}

	for _, c := range client.allCompletions() {
		if c.jobID == 202 {
			if c.status != "failed" || c.errMsg != "timeout after 1s" {
				t.Fatalf("completion = %+v, want a 1s timeout failure", c)
			}
			return
		}
	}
	t.Fatal("timed out job was never completed")
}

func TestActiveJobIDsTracksRunningJob(t *testing.T) {
	oldRoot := sitesRoot
	sitesRoot = t.TempDir()
	t.Cleanup(func() { sitesRoot = oldRoot })

	client := &fakeJobClient{}
	e := NewJobEngine(client)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.ExecuteWithTimeout(ctx, 203, "command", map[string]any{
			"site_name": "demo",
			"command":   "sleep 30",
		}, 30)
		close(done)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ids := e.ActiveJobIDs()
		if len(ids) == 1 && ids[0] == 203 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ids := e.ActiveJobIDs(); len(ids) != 1 || ids[0] != 203 {
		t.Fatalf("active jobs = %v, want [203]", ids)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled job did not return")
	}
	if ids := e.ActiveJobIDs(); len(ids) != 0 {
		t.Fatalf("active jobs after cancel = %v, want none", ids)
	}
}
