package jobengine

func validateSSHNitchConfigureAction(params map[string]any) error {
	_, err := parseSSHNitchConfigParams(params)
	return err
}

func runSSHNitchConfigureAction(ac *ActionContext) (any, error) {
	ac.Logf("[sshnitch] applying configuration...")
	result, err := configureSSHNitch(ac.Ctx, ac.Params, ac.Log)
	if err != nil {
		return nil, err
	}
	ac.Logf("[sshnitch] configured (version %s, hooks: pam=%t sshrc=%t)",
		result.Status.Version, result.Status.Hooks.PAM, result.Status.Hooks.SSHRC)
	return result, nil
}

func runSSHNitchTestAction(ac *ActionContext) (any, error) {
	ac.Logf("[sshnitch] sending test notification...")
	result, err := testSSHNitch(ac.Ctx, ac.Log)
	if err != nil {
		return nil, err
	}
	ac.Logf("[sshnitch] test notification sent to %s", result.Status.EndpointMasked)
	return result, nil
}

func runSSHNitchUpdateAction(ac *ActionContext) (any, error) {
	ac.Logf("[sshnitch] updating binary...")
	result, err := updateSSHNitchBinary(ac.Ctx, ac.Log)
	if err != nil {
		return nil, err
	}
	if result.Changed {
		ac.Logf("[sshnitch] updated %s -> %s", result.PreviousVersion, result.Version)
	} else {
		ac.Logf("[sshnitch] already up to date (%s)", result.Version)
	}
	return result, nil
}

func runSSHNitchStatusAction(ac *ActionContext) (any, error) {
	ac.Logf("[sshnitch] reading status...")
	status := ReadSSHNitchStatus(ac.Ctx)
	ac.Logf("[sshnitch] installed=%t configured=%t version=%s", status.Installed, status.Configured, status.Version)
	return SSHNitchActionResult{Status: status}, nil
}
