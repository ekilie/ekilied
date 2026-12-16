package jobengine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func runDeployAction(ac *ActionContext) (any, error) {
	ac.Logf("[deploy] deploying %s...", ac.SiteName)
	if err := runDeployScript(ac.DeployLk, ac.Ctx, ac.SiteName, ac.Params, ac.Log, ac.Logf); err != nil {
		return nil, err
	}
	return nil, nil
}

// runDeployScript performs the full deploy workflow: acquire lock, clone/pull repo,
// copy env.example, write .env, write deploy script, and run it.
func runDeployScript(deployLk *DeployLock, ctx context.Context, siteName string, params map[string]any, lb *LogBatcher, logf func(string, ...any)) error {
	if !deployLk.TryAcquire(siteName, 0) {
		return fmt.Errorf("deploy already in progress for site: %s", siteName)
	}
	defer deployLk.Release(siteName)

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
