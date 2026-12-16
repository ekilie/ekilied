package jobengine

import "strings"

func validateSSHKeySyncAction(params map[string]any) error {
	_, keys, err := parseSSHKeySyncParams(params)
	if err != nil {
		return err
	}
	_, err = normalizeSSHKeyList(keys)
	return err
}

func validateSSHKeyPublicKeyAction(params map[string]any) error {
	publicKey, _ := params["public_key"].(string)
	_, err := normalizeSSHPublicKey(publicKey)
	return err
}

func runSSHKeySyncAction(ac *ActionContext) (any, error) {
	version, keys, err := parseSSHKeySyncParams(ac.Params)
	if err != nil {
		return nil, err
	}
	ac.Logf("[ssh] reconciling %d assigned key(s), version %d...", len(keys), version)
	result, err := managedSSHKeys.Sync(version, keys)
	if err != nil {
		return nil, err
	}
	if result.Stale {
		ac.Logf("[ssh] ignored stale sync version %d (last applied %d)", version, result.Version)
	} else {
		ac.Logf("[ssh] applied version %d: %d added, %d removed across %s",
			result.Version, result.Added, result.Removed, strings.Join(result.Accounts, ", "))
	}
	return result, nil
}

func runSSHKeyAddAction(ac *ActionContext) (any, error) {
	publicKey, _ := ac.Params["public_key"].(string)
	ac.Logf("[ssh] adding key (legacy action)")
	if err := managedSSHKeys.Add(publicKey); err != nil {
		return nil, err
	}
	return nil, nil
}

func runSSHKeyRemoveAction(ac *ActionContext) (any, error) {
	publicKey, _ := ac.Params["public_key"].(string)
	ac.Logf("[ssh] removing key (legacy action)")
	if err := managedSSHKeys.Remove(publicKey); err != nil {
		return nil, err
	}
	return nil, nil
}
