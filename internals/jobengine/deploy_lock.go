package jobengine

import "sync"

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
