package jobengine

func runSSLIssueAction(ac *ActionContext) (any, error) {
	domain, _ := ac.Params["domain"].(string)
	ac.Logf("[ssl] issuing certificate for %s...", domain)
	result, err := issueSSL(ac.Ctx, ac.Log, ac.SiteName, ac.Params)
	if err != nil {
		return nil, err
	}
	ac.Logf("[ssl] certificate issued and installed for %s", domain)
	return result, nil
}
