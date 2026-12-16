package jobengine

func runInstallNginxAction(ac *ActionContext) (any, error) {
	ac.Logf("[system] installing nginx...")
	if err := installNginx(ac.Ctx, ac.Log); err != nil {
		return nil, err
	}
	return nil, nil
}

func runSiteRawNginxAction(ac *ActionContext) (any, error) {
	rawCfg, _ := ac.Params["raw_config"].(string)
	if err := writeNginxConfig(ac.Ctx, ac.Log, ac.SiteName, rawCfg); err != nil {
		return nil, err
	}
	return nil, nil
}

func runReadNginxConfigAction(ac *ActionContext) (any, error) {
	ac.Logf("[nginx] reading config for %s...", ac.SiteName)
	config, err := readNginxConfig(ac.SiteName)
	if err != nil {
		return nil, err
	}
	ac.Logf("[nginx] config read successfully")
	return map[string]string{"config": config}, nil
}
