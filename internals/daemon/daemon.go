package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/ekilie/ekilied/internals/config"
	"github.com/ekilie/ekilied/internals/dnsrepair"
	"github.com/ekilie/ekilied/internals/dtos"
	"github.com/ekilie/ekilied/internals/jobengine"
	"github.com/ekilie/ekilied/internals/models"
	"github.com/ekilie/ekilied/internals/releasesign"
	"gorm.io/gorm"
)

const dnsCheckInterval = 5 * time.Minute

type Ekilied struct {
	cfg    *config.Config
	db     *gorm.DB
	ws     *WSClient
	engine *jobengine.JobEngine
	docker *DockerService
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	dnsMu     sync.RWMutex
	dnsHealth dnsrepair.Health
}

func New(cfg *config.Config, db *gorm.DB) (*Ekilied, error) {
	ctx, cancel := context.WithCancel(context.Background())

	e := &Ekilied{
		cfg:    cfg,
		db:     db,
		ctx:    ctx,
		cancel: cancel,
	}

	e.ws = NewWSClient(cfg, ctx, func(jobCtx context.Context, jobID uint) {
		e.engine.HandleJobTrigger(jobCtx, jobID)
	}, func(jobCtx context.Context, jobID uint, action string, params map[string]any, timeoutSeconds int) {
		e.engine.HandleJobTriggerFullWithTimeout(jobCtx, jobID, action, params, timeoutSeconds)
	})
	e.engine = jobengine.NewJobEngine(e.ws)

	return e, nil
}

func (e *Ekilied) Config() *config.Config {
	return e.cfg
}

func (e *Ekilied) Register() (sessionToken, daemonID string, err error) {
	return e.ws.Register(e.ctx, e.capabilityDTOs())
}

func (e *Ekilied) capabilityDTOs() []dtos.Capability {
	return []dtos.Capability{
		{Name: "nginx", Available: commandExists("nginx", "-v")},
		{Name: "node", Available: commandExists("node", "--version")},
		{Name: "npm", Available: commandExists("npm", "--version")},
		{Name: "docker", Available: commandExists("docker", "--version")},
		{Name: "certbot", Available: commandExists("certbot", "--version")},
		{Name: "git", Available: commandExists("git", "--version")},
		{Name: "systemd", Available: commandExists("systemctl", "--version")},
		{Name: "php", Available: commandExists("php", "--version")},
		{Name: "composer", Available: commandExists("composer", "--version")},
		{Name: "ssh_key_sync", Available: true},
		{Name: "system_dns_repair", Available: true},
	}
}

// saveIdentity atomically replaces the stored identity with ident. The
// delete and insert run in one transaction, so a crash or write error can
// never leave the daemon with no usable identity row.
func saveIdentity(db *gorm.DB, ident *models.Identity) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("1 = 1").Delete(&models.Identity{}).Error; err != nil {
			return fmt.Errorf("clear identity: %w", err)
		}
		if err := tx.Create(ident).Error; err != nil {
			return fmt.Errorf("create identity: %w", err)
		}
		return nil
	})
}

// RegisterAndSave performs the one-time registration handshake and persists
// the resulting identity. It is safe to call before Start.
func (e *Ekilied) RegisterAndSave() error {
	sessionToken, daemonID, err := e.ws.Register(e.ctx, e.capabilityDTOs())
	if err != nil {
		return fmt.Errorf("registration failed: %w", err)
	}
	e.cfg.SessionToken = sessionToken
	e.cfg.AgentID = daemonID

	ident := &models.Identity{
		AgentID:      daemonID,
		ServerID:     e.cfg.ServerID,
		SessionToken: sessionToken,
		APIURL:       e.cfg.APIURL,
		WsURL:        e.cfg.WsURL,
		PollInterval: e.cfg.PollInterval,
		Connected:    true,
		Version:      config.Version,
	}
	if err := saveIdentity(e.db, ident); err != nil {
		return fmt.Errorf("persist identity: %w", err)
	}
	log.Printf("identity persisted: agent_id=%s", daemonID)
	return nil
}

func (e *Ekilied) Start() error {
	log.Println("ekilied starting...")

	if e.cfg.NeedsRegistration() {
		if err := e.RegisterAndSave(); err != nil {
			return err
		}
	}

	e.detectCapabilities()

	// Serve a branded page for hosts that no site claims. Without an explicit
	// catch-all, nginx answers unknown Host headers with the first loaded site,
	// which would leak one tenant's content on another tenant's domain.
	if err := jobengine.EnsureDefaultServer(e.ctx, os.Stderr); err != nil {
		log.Printf("[default] catch-all vhost not installed: %v", err)
	}

	// Make sure pm2 restores sites at boot. The process list itself is saved
	// after each successful deploy.
	jobengine.EnsurePM2Persistence(e.ctx)

	dockerSvc, err := NewDockerService(e)
	if err == nil {
		e.docker = dockerSvc
		e.ws.SetDockerService(dockerSvc)
		log.Println("docker monitoring enabled")
	} else {
		log.Println("docker monitoring disabled:", err)
	}

	e.wg.Go(func() { ; e.heartbeatLoop() })
	e.wg.Go(func() { ; e.dnsLoop() })

	e.wg.Go(func() { ; e.ws.Connect(e.ctx) })

	e.wg.Go(func() { ; e.httpPollLoop() })

	if e.cfg.AutoUpdate {
		if _, err := releasesign.PublicKeys(); err != nil {
			log.Printf("[update] auto-update disabled: %v", err)
		} else {
			e.wg.Go(func() { ; e.updateCheckLoop() })
		}
	} else {
		log.Println("auto-update disabled")
	}

	log.Println("ekilied running")
	return nil
}

// Update collaborators exist as vars so tests can stub the network check,
// the binary swap, and the systemd/exec restart.
var (
	checkForUpdateFunc = jobengine.CheckForUpdate
	selfUpdateFunc     = jobengine.SelfUpdate
	restartDaemonFunc  = jobengine.RestartDaemon
)

// updateCheckLoop checks for a new release immediately on startup, then every
// update_check_interval. It returns after an update was applied and the
// restart was initiated (or when the context is cancelled).
func (e *Ekilied) updateCheckLoop() {
	interval := time.Duration(e.cfg.UpdateCheckInterval) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	repo := "ekilie/ekilied"
	log.Printf("[update] checking for updates every %ds", e.cfg.UpdateCheckInterval)

	for {
		if e.checkAndUpdate(repo) {
			return
		}
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// checkAndUpdate runs one update check/apply cycle and reports whether the
// loop should stop because the daemon is restarting into a new binary.
func (e *Ekilied) checkAndUpdate(repo string) bool {
	release, available, err := checkForUpdateFunc(repo, config.Version)
	if err != nil {
		log.Printf("[update] check failed: %v", err)
		return false
	}
	if !available {
		log.Printf("[update] already up to date (%s)", config.Version)
		return false
	}
	log.Printf("[update] new version available: %s", release.TagName)
	if err := selfUpdateFunc(repo, release); err != nil {
		if errors.Is(err, jobengine.ErrUpdateInProgress) {
			log.Printf("[update] another update is already in progress, skipping")
			return false
		}
		log.Printf("[update] failed: %v", err)
		return false
	}
	log.Printf("[update] updated, restarting...")
	if err := restartDaemonFunc(e.ctx); err != nil {
		log.Printf("[update] restart failed: %v (old binary still running, will retry on next check)", err)
		return false
	}
	return true
}

// defaultShutdownTimeout is the graceful window when the config does not set
// shutdown_timeout. Keep the systemd unit's TimeoutStopSec above this plus a
// margin so systemd does not SIGKILL before the daemon gives up.
const defaultShutdownTimeout = 30 * time.Second

func (e *Ekilied) Stop() {
	timeout := defaultShutdownTimeout
	if e.cfg != nil && e.cfg.ShutdownTimeout > 0 {
		timeout = time.Duration(e.cfg.ShutdownTimeout) * time.Second
	}
	e.StopWithTimeout(timeout)
}

// StopWithTimeout cancels the daemon and waits at most timeout for its workers
// and in-flight jobs. It always writes the disconnected presence state and
// returns, even when a job ignores cancellation, so systemd does not have to
// SIGKILL the daemon. Stragglers are reported by job ID for diagnosis.
func (e *Ekilied) StopWithTimeout(timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}
	log.Printf("stopping ekilied (graceful window %s)...", timeout)

	if e.cancel != nil {
		e.cancel()
	}
	if e.docker != nil {
		e.docker.Close()
	}

	if ids := e.activeJobIDs(); len(ids) > 0 {
		log.Printf("[stop] waiting for %d in-flight job(s): %v", len(ids), ids)
	}

	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		log.Println("[stop] all workers stopped")
	case <-time.After(timeout):
		if ids := e.activeJobIDs(); len(ids) > 0 {
			log.Printf("[stop] graceful window expired; %d job(s) still running: %v", len(ids), ids)
		} else {
			log.Println("[stop] graceful window expired with no tracked jobs")
		}
	}

	if e.db != nil {
		if err := e.db.Model(&models.Identity{}).Where("1 = 1").Update("connected", false).Error; err != nil {
			log.Printf("[stop] presence update failed: %v", err)
		}
	}
	log.Println("ekilied stopped")
}

// activeJobIDs returns sorted job IDs, or nil when the engine is absent.
func (e *Ekilied) activeJobIDs() []uint {
	if e.engine == nil {
		return nil
	}
	return e.engine.ActiveJobIDs()
}

func (e *Ekilied) heartbeatLoop() {
	ticker := time.NewTicker(time.Duration(e.cfg.HeartbeatInterval) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			if err := e.sendHeartbeat(e.ctx); err != nil {
				log.Printf("heartbeat failed: %v", err)
			}
		}
	}
}

// dnsLoop checks resolution every five minutes and repairs it locally when it
// is broken. It runs inside the daemon, so recovery never depends on the
// control plane being reachable.
func (e *Ekilied) dnsLoop() {
	hosts := dnsrepair.DefaultHosts(e.cfg.APIURL)
	checkAndRepair := func() {
		ctx, cancel := context.WithTimeout(e.ctx, 60*time.Second)
		defer cancel()
		result, err := dnsrepair.Repair(ctx, false, hosts)
		if err != nil {
			log.Printf("[dns] background repair failed: %v", err)
		}
		e.setDNSHealth(result.Health)
	}
	checkAndRepair()

	ticker := time.NewTicker(dnsCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			checkAndRepair()
		}
	}
}

func (e *Ekilied) setDNSHealth(health dnsrepair.Health) {
	e.dnsMu.Lock()
	e.dnsHealth = health
	e.dnsMu.Unlock()
}

// DNSHealth returns the last DNS check, safe for the heartbeat goroutine.
func (e *Ekilied) DNSHealth() dnsrepair.Health {
	e.dnsMu.RLock()
	defer e.dnsMu.RUnlock()
	return e.dnsHealth
}

// pollInterval is the configured job poll cadence, used whether or not the
// WebSocket is connected. WS triggers are real time; polling is the catch-up
// channel, so a single interval keeps the poll_interval knob predictable.
func (e *Ekilied) pollInterval() time.Duration {
	return time.Duration(e.cfg.PollInterval) * time.Second
}

func (e *Ekilied) httpPollLoop() {
	interval := e.pollInterval()
	for {
		timer := time.NewTimer(interval)
		select {
		case <-e.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		jobs, err := e.ws.PollJobs(e.ctx)
		if err != nil {
			continue
		}
		for _, job := range jobs {
			if e.engine.IsDispatched(job.ID) {
				log.Printf("polled job %d already dispatched via WS, skipping", job.ID)
				continue
			}
			log.Printf("polled job: id=%d action=%s", job.ID, job.Action)
			go e.engine.HandleJobTrigger(e.ctx, job.ID)
		}
	}
}

func (e *Ekilied) detectCapabilities() {
	log.Println("detecting capabilities...")
	caps := []models.Capability{
		{Name: "nginx", Available: commandExists("nginx", "-v")},
		{Name: "node", Available: commandExists("node", "--version")},
		{Name: "npm", Available: commandExists("npm", "--version")},
		{Name: "docker", Available: commandExists("docker", "--version")},
		{Name: "certbot", Available: commandExists("certbot", "--version")},
		{Name: "git", Available: commandExists("git", "--version")},
		{Name: "systemd", Available: commandExists("systemctl", "--version")},
		{Name: "php", Available: commandExists("php", "--version")},
		{Name: "composer", Available: commandExists("composer", "--version")},
		{Name: "ssh_key_sync", Available: true},
		{Name: "system_dns_repair", Available: true},
	}

	for _, cap := range caps {
		e.db.Where("name = ?", cap.Name).Delete(&models.Capability{})
		e.db.Create(&cap)
		if cap.Available {
			log.Printf("  ✓ %s", cap.Name)
		} else {
			log.Printf("  ✗ %s", cap.Name)
		}
	}
}

func commandExists(name string, args ...string) bool {
	cmd := exec.Command(name, args...)
	return cmd.Run() == nil
}
