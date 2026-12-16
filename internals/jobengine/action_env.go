package jobengine

func runReadEnvAction(ac *ActionContext) (any, error) {
	ac.Logf("[env] reading .env for %s...", ac.SiteName)
	content, err := readEnvFile(ac.SiteName, ac.Params)
	if err != nil {
		return nil, err
	}
	ac.Logf("[env] .env read successfully (%d bytes)", len(content))
	return map[string]string{"content": content}, nil
}

func runWriteEnvAction(ac *ActionContext) (any, error) {
	ac.Logf("[env] writing .env for %s...", ac.SiteName)
	if err := writeEnvContent(ac.SiteName, ac.Params); err != nil {
		return nil, err
	}
	return nil, nil
}

func runUpdateEnvAction(ac *ActionContext) (any, error) {
	if err := writeEnvFile(ac.SiteName, ac.Params); err != nil {
		return nil, err
	}
	return nil, nil
}
