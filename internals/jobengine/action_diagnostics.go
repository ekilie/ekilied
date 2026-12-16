package jobengine

func runDiagnosticsAction(ac *ActionContext) (any, error) {
	return runDiagnostics(ac.Log, ac.Logf), nil
}
