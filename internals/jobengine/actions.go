package jobengine

import (
	"context"
	"time"
)

// defaultJobTimeout is the hard ceiling for a normal job when the control
// plane does not send a smaller value. Deploys get a larger budget because a
// first Docker image build can legitimately take much longer. Variables so
// tests can shorten them.
var defaultJobTimeout = 30 * time.Minute
var defaultDeployTimeout = 90 * time.Minute
var maxDeployTimeout = 180 * time.Minute

type timeoutProfile int

const (
	timeoutDefault timeoutProfile = iota
	timeoutDeploy
)

// ActionContext carries the engine-owned runtime for one action execution.
// Actions use it for logging, context cancellation and (only when ordering
// requires it) reporting completion.
type ActionContext struct {
	Ctx       context.Context
	NotifyCtx context.Context
	JobID     uint
	Action    string
	Params    map[string]any
	SiteName  string
	Log       *LogBatcher
	Client    JobClient
	DeployLk  *DeployLock

	// completed records that an action reported its own final status. The
	// engine's final Complete call is then a no-op.
	completed bool
}

// Logf writes an engine-generated info line for this job.
func (c *ActionContext) Logf(format string, args ...any) {
	c.Log.Writef("info", "system", format, args...)
}

// Complete reports the job result at most once. Most actions return their
// result and error to the engine; actions with custom completion ordering
// (self_update) call Complete directly.
func (c *ActionContext) Complete(status, errMsg string, result any) error {
	if c.completed {
		return nil
	}
	c.completed = true
	return c.Client.CompleteJob(c.NotifyCtx, c.JobID, status, errMsg, c.Action, result)
}

// ActionHandler executes one action and returns its result. Returning an
// error lets the engine report the failure with the usual timeout and error
// truncation rules.
type ActionHandler func(*ActionContext) (any, error)

// ActionSpec is the single registration point for an agent action. Validation,
// timeout behaviour and scoping live beside the handler instead of in the
// engine switch.
type ActionSpec struct {
	SiteScoped   bool
	DaemonScoped bool
	Timeout      timeoutProfile
	Validate     func(map[string]any) error
	Run          ActionHandler
}

// actionRegistry maps every supported action name to its handler and policy.
// Adding an action is one entry here plus its action file.
var actionRegistry = map[string]ActionSpec{
	"site_create":               {SiteScoped: true, Run: runSiteCreateAction},
	"site_delete":               {SiteScoped: true, Run: runSiteDeleteAction},
	"site_sync":                 {SiteScoped: true, Run: runSiteSyncAction},
	"command":                   {SiteScoped: true, Run: runCommandAction},
	"install_nginx":             {Run: runInstallNginxAction},
	"install_node":              {Run: runInstallNodeAction},
	"install_bun":               {Run: runInstallBunAction},
	"deploy":                    {SiteScoped: true, Timeout: timeoutDeploy, Run: runDeployAction},
	"read_env":                  {SiteScoped: true, Run: runReadEnvAction},
	"write_env":                 {SiteScoped: true, Run: runWriteEnvAction},
	"update_env":                {SiteScoped: true, Run: runUpdateEnvAction},
	"site_raw_nginx":            {SiteScoped: true, Run: runSiteRawNginxAction},
	"read_nginx_config":         {SiteScoped: true, Run: runReadNginxConfigAction},
	"ssl_issue":                 {Run: runSSLIssueAction},
	"ssh_key_sync":              {Validate: validateSSHKeySyncAction, Run: runSSHKeySyncAction},
	"ssh_key_add":               {Validate: validateSSHKeyPublicKeyAction, Run: runSSHKeyAddAction},
	"ssh_key_remove":            {Validate: validateSSHKeyPublicKeyAction, Run: runSSHKeyRemoveAction},
	"system_dns_repair":         {Validate: validateDNSRepairAction, Run: runDNSRepairAction},
	"service_restart":           {Run: runServiceRestartAction},
	"daemon_install_supervisor": {Run: runDaemonInstallSupervisorAction},
	"daemon_create":             {SiteScoped: true, DaemonScoped: true, Run: runDaemonCreateAction},
	"daemon_delete":             {SiteScoped: true, DaemonScoped: true, Run: runDaemonDeleteAction},
	"daemon_restart":            {SiteScoped: true, DaemonScoped: true, Run: runDaemonRestartAction},
	"diagnostics":               {Run: runDiagnosticsAction},
	"self_update":               {Run: runSelfUpdateAction},
	"sshnitch_configure":        {Validate: validateSSHNitchConfigureAction, Run: runSSHNitchConfigureAction},
	"sshnitch_test":             {Run: runSSHNitchTestAction},
	"sshnitch_update":           {Run: runSSHNitchUpdateAction},
	"sshnitch_status":           {Run: runSSHNitchStatusAction},
}

func timeoutProfileFor(action string) timeoutProfile {
	if spec, ok := actionRegistry[action]; ok {
		return spec.Timeout
	}
	return timeoutDefault
}

// effectiveJobTimeout applies the per-job timeout with the action ceiling. A
// missing or non-positive value uses the action default. Deploys can be
// customized up to maxDeployTimeout.
func effectiveJobTimeout(action string, seconds int) time.Duration {
	defaultTimeout := defaultJobTimeout
	maxTimeout := defaultJobTimeout
	if timeoutProfileFor(action) == timeoutDeploy {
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
