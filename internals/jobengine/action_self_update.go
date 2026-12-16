package jobengine

import (
	"errors"
	"fmt"

	"github.com/ekilie/ekilied/internals/config"
)

func runSelfUpdateAction(ac *ActionContext) (any, error) {
	ac.Logf("[update] checking for updates...")
	repo := "ekilie/ekilied"
	release, available, err := CheckForUpdate(repo, config.Version)
	if err != nil {
		return nil, fmt.Errorf("check failed: %w", err)
	}
	if !available {
		ac.Logf("[update] already up to date (current: %s)", config.Version)
		return nil, nil
	}
	ac.Logf("[update] found %s (current: %s), downloading...", release.TagName, config.Version)
	if err := SelfUpdate(repo, release); err != nil {
		if errors.Is(err, ErrUpdateInProgress) {
			ac.Logf("[update] another update is already in progress")
		}
		return nil, err
	}
	// Binary replaced. finishSelfUpdateWithComplete reports success and
	// restarts so the new binary takes effect. A restart failure is a job
	// failure: the old binary is still running and the update was not applied.
	if err := finishSelfUpdateWithComplete(ac.Ctx, ac.JobID, ac.Action, ac.Log, ac.Logf, func() {
		if err := ac.Complete("success", "", nil); err != nil {
			log.Printf("complete job %d failed: %v", ac.JobID, err)
		}
	}); err != nil {
		return nil, err
	}
	return nil, nil
}
