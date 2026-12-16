package jobengine

func runDaemonInstallSupervisorAction(ac *ActionContext) (any, error) {
	ac.Logf("[daemon] installing supervisor...")
	if err := installSupervisor(ac.Ctx, ac.Log); err != nil {
		return nil, err
	}
	return nil, nil
}

func runDaemonCreateAction(ac *ActionContext) (any, error) {
	name, _ := ac.Params["name"].(string)
	command, _ := ac.Params["command"].(string)
	scale, _ := ac.Params["scale"].(float64)
	if err := createSupervisorConfig(ac.SiteName, name, command, int(scale), ac.Params); err != nil {
		return nil, err
	}
	return supervisorProgramResult(ac.SiteName, name), nil
}

func runDaemonDeleteAction(ac *ActionContext) (any, error) {
	name, _ := ac.Params["name"].(string)
	if err := deleteSupervisorConfig(ac.SiteName, name); err != nil {
		return nil, err
	}
	return nil, nil
}

func runDaemonRestartAction(ac *ActionContext) (any, error) {
	name, _ := ac.Params["name"].(string)
	if err := restartSupervisorProgram(ac.Ctx, ac.Log, ac.SiteName, name); err != nil {
		return nil, err
	}
	return supervisorProgramResult(ac.SiteName, name), nil
}
