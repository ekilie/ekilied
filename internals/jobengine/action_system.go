package jobengine

func runInstallNodeAction(ac *ActionContext) (any, error) {
	if err := installNode(ac.Ctx, ac.Log, ac.Logf); err != nil {
		return nil, err
	}
	return nil, nil
}

func runInstallBunAction(ac *ActionContext) (any, error) {
	if err := installBun(ac.Ctx, ac.Log, ac.Logf); err != nil {
		return nil, err
	}
	return nil, nil
}

func runServiceRestartAction(ac *ActionContext) (any, error) {
	service, _ := ac.Params["service"].(string)
	ac.Logf("[service] restarting %s...", service)
	if err := restartService(ac.Ctx, ac.Log, ac.JobID, service); err != nil {
		return nil, err
	}
	return nil, nil
}
