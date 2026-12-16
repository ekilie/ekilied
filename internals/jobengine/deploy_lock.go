package jobengine

import (
	"fmt"
	"sync"
	"time"
)

// DeployLockHolder describes the job currently holding a site's deploy lock.
type DeployLockHolder struct {
	JobID      uint
	AcquiredAt time.Time
	Age        time.Duration
}

// DeployLockConflictError is returned when a site already has a deploy in
// progress. It names the holding job and how long it has held the lock so
// operators can tell whether to wait or investigate a stuck job.
type DeployLockConflictError struct {
	SiteName string
	Holder   DeployLockHolder
}

func (e *DeployLockConflictError) Error() string {
	return fmt.Sprintf("deploy already in progress for site: %s (job %d, %s)",
		e.SiteName, e.Holder.JobID, formatDuration(e.Holder.Age))
}

type deployLockEntry struct {
	jobID      uint
	acquiredAt time.Time
}

// DeployLock ensures only one deploy runs per site at a time. Each lock
// records the job that acquired it so a stale release from another job cannot
// unlock someone else's deploy.
type DeployLock struct {
	mu     sync.Mutex
	active map[string]deployLockEntry
	now    func() time.Time
}

// NewDeployLock creates a new DeployLock.
func NewDeployLock() *DeployLock {
	return newDeployLock(time.Now)
}

func newDeployLock(now func() time.Time) *DeployLock {
	if now == nil {
		now = time.Now
	}
	return &DeployLock{
		active: make(map[string]deployLockEntry),
		now:    now,
	}
}

// TryAcquire attempts to acquire the deploy lock for a site and job. A
// non-zero jobID is required so lock ownership can be audited. On conflict it
// returns a *DeployLockConflictError naming the holder and its age.
func (dl *DeployLock) TryAcquire(siteName string, jobID uint) error {
	if jobID == 0 {
		return fmt.Errorf("deploy lock for site %s requires a non-zero job id", siteName)
	}

	dl.mu.Lock()
	defer dl.mu.Unlock()
	if holder, exists := dl.active[siteName]; exists {
		age := dl.now().Sub(holder.acquiredAt)
		if age < 0 {
			age = 0
		}
		return &DeployLockConflictError{
			SiteName: siteName,
			Holder: DeployLockHolder{
				JobID:      holder.jobID,
				AcquiredAt: holder.acquiredAt,
				Age:        age,
			},
		}
	}
	dl.active[siteName] = deployLockEntry{
		jobID:      jobID,
		acquiredAt: dl.now(),
	}
	return nil
}

// Release releases the deploy lock only if jobID is the current holder. It
// returns false and logs a warning when the lock is not held or belongs to a
// different job, so a stale release cannot unlock another deploy.
func (dl *DeployLock) Release(siteName string, jobID uint) bool {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	holder, exists := dl.active[siteName]
	if !exists {
		log.Warn("deploy lock release ignored: lock not held",
			"event", "deploy_lock_release_not_held",
			"site", siteName,
			"job_id", jobID)
		return false
	}
	if holder.jobID != jobID {
		log.Warn("deploy lock release ignored: job does not own lock",
			"event", "deploy_lock_release_mismatch",
			"site", siteName,
			"caller_job_id", jobID,
			"holder_job_id", holder.jobID)
		return false
	}
	delete(dl.active, siteName)
	return true
}
