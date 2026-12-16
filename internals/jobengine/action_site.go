package jobengine

func runSiteCreateAction(ac *ActionContext) (any, error) {
	ac.Logf("[site] creating site %s...", ac.SiteName)
	if err := createSite(ac.Ctx, ac.Log, ac.SiteName, ac.Params, ac.Logf); err != nil {
		return nil, err
	}
	return nil, nil
}

func runSiteDeleteAction(ac *ActionContext) (any, error) {
	ac.Logf("[site] deleting site %s...", ac.SiteName)
	cleanupSupervisorForSite(ac.SiteName)
	stopSiteProcess(ac.Ctx, ac.SiteName, ac.Logf)
	if err := removeNginxConfig(ac.Ctx, ac.Log, ac.SiteName); err != nil {
		ac.Logf("[site] warning: could not remove nginx config: %v", err)
	}
	deleteSiteCertificates(ac.Ctx, stringSliceParam(ac.Params["domains"]), ac.Logf)
	if err := removeSiteDir(ac.SiteName); err != nil {
		return nil, err
	}
	return nil, nil
}

func runSiteSyncAction(ac *ActionContext) (any, error) {
	ac.Logf("[sync] syncing site %s...", ac.SiteName)
	if err := syncSite(ac.DeployLk, ac.JobID, ac.Ctx, ac.SiteName, ac.Params, ac.Log, ac.Logf); err != nil {
		return nil, err
	}
	return nil, nil
}

func runCommandAction(ac *ActionContext) (any, error) {
	ac.Logf("[command] running on %s...", ac.SiteName)
	if err := runSiteCommand(ac.Ctx, ac.SiteName, ac.Params, ac.Log); err != nil {
		return nil, err
	}
	return nil, nil
}
