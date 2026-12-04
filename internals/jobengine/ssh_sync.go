package jobengine

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	// defaultSSHKeyStatePath stores the last applied sync version and the
	// authorized_keys lines this daemon installed. Manual keys are never added
	// to this file, so a sync can never remove them.
	defaultSSHKeyStatePath = "/var/lib/ekilied/ssh_keys.json"

	// maxSSHKeysPerSync bounds a single desired-state payload. A legitimate
	// server has a handful of keys; anything larger is a bug or abuse.
	maxSSHKeysPerSync = 200
	maxSSHKeyBytes    = 16 * 1024
)

// SSHKeySyncKey is one assigned key in a desired-state sync payload.
type SSHKeySyncKey struct {
	ID        uint   `json:"id"`
	PublicKey string `json:"public_key"`
}

// SSHKeySyncResult is reported back to the control plane after a sync.
type SSHKeySyncResult struct {
	Version  uint64   `json:"version"`
	Applied  bool     `json:"applied"`
	Stale    bool     `json:"stale,omitempty"`
	Added    int      `json:"added"`
	Removed  int      `json:"removed"`
	Accounts []string `json:"accounts,omitempty"`
}

// sshKeyState is persisted at statePath. Managed is keyed by account name so
// a key installed for root is not treated as managed for ubuntu when it was
// placed there manually. Keys the daemon did not append are never listed.
type sshKeyState struct {
	Version uint64              `json:"version"`
	Managed map[string][]string `json:"managed,omitempty"`
}

// sshKeyManager serializes every SSH key mutation per daemon. jobengine runs up
// to 10 jobs concurrently, so add, remove and sync must share this lock or a
// delayed remove can delete a key that a later assign just installed.
type sshKeyManager struct {
	mu        sync.Mutex
	statePath string
	accounts  func() []sshAccount
}

var managedSSHKeys = newSSHKeyManager(defaultSSHKeyStatePath, sshKeyAccounts)

func newSSHKeyManager(statePath string, accounts func() []sshAccount) *sshKeyManager {
	if accounts == nil {
		accounts = sshKeyAccounts
	}
	return &sshKeyManager{statePath: statePath, accounts: accounts}
}

// Sync reconciles every managed account to the desired key list. A version
// older than the last applied version is ignored. Equal versions are applied
// again so a manual sync can repair drift.
func (m *sshKeyManager) Sync(version uint64, keys []SSHKeySyncKey) (SSHKeySyncResult, error) {
	if version == 0 {
		return SSHKeySyncResult{}, fmt.Errorf("ssh key sync version is required")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	state, err := m.loadState()
	if err != nil {
		return SSHKeySyncResult{}, err
	}
	if version < state.Version {
		log.Printf("ssh key sync: ignoring stale version %d (last applied %d)", version, state.Version)
		return SSHKeySyncResult{Version: state.Version, Stale: true}, nil
	}

	desired, err := normalizeSSHKeyList(keys)
	if err != nil {
		return SSHKeySyncResult{}, err
	}

	result, failures := m.reconcileLocked(state, desired)
	if len(failures) > 0 {
		// Keep the previous version so a retry of this same sync is not
		// treated as stale. Managed-key tracking is still persisted.
		result.Version = state.Version
		if err := m.saveState(state); err != nil {
			failures = append(failures, fmt.Sprintf("save state: %v", err))
		}
		return result, fmt.Errorf("ssh key sync: %s", strings.Join(failures, "; "))
	}

	state.Version = version
	if err := m.saveState(state); err != nil {
		return result, fmt.Errorf("save ssh key state: %w", err)
	}
	result.Applied = true
	result.Version = state.Version
	log.Printf("ssh key sync: applied version %d (%d added, %d removed) for %s",
		version, result.Added, result.Removed, strings.Join(result.Accounts, ", "))
	return result, nil
}

// Add is the compatibility wrapper for ssh_key_add. It installs one key on
// every managed account and records only the lines it actually appended.
func (m *sshKeyManager) Add(publicKey string) error {
	publicKey, err := normalizeSSHPublicKey(publicKey)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	state, err := m.loadState()
	if err != nil {
		return err
	}
	accounts := m.accounts()
	if len(accounts) == 0 {
		return fmt.Errorf("no SSH key target accounts found")
	}

	var failures []string
	for _, account := range accounts {
		managed := state.Managed[account.Name]
		desired := appendUnique(managed, publicKey)
		added, removed, nextManaged, err := reconcileSSHAccount(account, desired, managed)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", account.Name, err))
			continue
		}
		state.Managed[account.Name] = nextManaged
		if added > 0 || removed > 0 {
			log.Printf("ssh key add for %s: +%d -%d", account.Name, added, removed)
		}
	}
	if err := m.saveState(state); err != nil {
		failures = append(failures, fmt.Sprintf("save state: %v", err))
	}
	if len(failures) > 0 {
		return fmt.Errorf("add SSH key: %s", strings.Join(failures, "; "))
	}
	log.Printf("ssh key added for: %s", accountNames(accounts))
	return nil
}

// Remove is the compatibility wrapper for ssh_key_remove. It only removes
// keys this daemon installed and tracked. A byte-identical manual key survives.
func (m *sshKeyManager) Remove(publicKey string) error {
	publicKey, err := normalizeSSHPublicKey(publicKey)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	state, err := m.loadState()
	if err != nil {
		return err
	}
	accounts := m.accounts()
	if len(accounts) == 0 {
		return fmt.Errorf("no SSH key target accounts found")
	}

	var failures []string
	for _, account := range accounts {
		managed := state.Managed[account.Name]
		desired := removeString(managed, publicKey)
		added, removed, nextManaged, err := reconcileSSHAccount(account, desired, managed)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", account.Name, err))
			continue
		}
		state.Managed[account.Name] = nextManaged
		if added > 0 || removed > 0 {
			log.Printf("ssh key remove for %s: +%d -%d", account.Name, added, removed)
		}
	}
	if err := m.saveState(state); err != nil {
		failures = append(failures, fmt.Sprintf("save state: %v", err))
	}
	if len(failures) > 0 {
		return fmt.Errorf("remove SSH key: %s", strings.Join(failures, "; "))
	}
	log.Printf("ssh key removed for: %s", accountNames(accounts))
	return nil
}

// reconcileLocked applies the desired list to every account and mutates
// state.Managed. The version is updated by the caller.
func (m *sshKeyManager) reconcileLocked(state *sshKeyState, desired []string) (SSHKeySyncResult, []string) {
	accounts := m.accounts()
	result := SSHKeySyncResult{Accounts: make([]string, 0, len(accounts))}
	if len(accounts) == 0 {
		return result, []string{"no SSH key target accounts found"}
	}

	var failures []string
	for _, account := range accounts {
		managed := state.Managed[account.Name]
		added, removed, nextManaged, err := reconcileSSHAccount(account, desired, managed)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", account.Name, err))
			continue
		}
		state.Managed[account.Name] = nextManaged
		result.Accounts = append(result.Accounts, account.Name)
		result.Added += added
		result.Removed += removed
	}
	sort.Strings(result.Accounts)
	return result, failures
}

func (m *sshKeyManager) loadState() (*sshKeyState, error) {
	state := &sshKeyState{Managed: make(map[string][]string)}
	data, err := os.ReadFile(m.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return state, nil
		}
		return nil, fmt.Errorf("read SSH key state %s: %w", m.statePath, err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return state, nil
	}
	if err := json.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("parse SSH key state %s: %w", m.statePath, err)
	}
	if state.Managed == nil {
		state.Managed = make(map[string][]string)
	}
	return state, nil
}

func (m *sshKeyManager) saveState(state *sshKeyState) error {
	if state.Managed == nil {
		state.Managed = make(map[string][]string)
	}
	for name, keys := range state.Managed {
		sort.Strings(keys)
		state.Managed[name] = keys
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal SSH key state: %w", err)
	}
	dir := filepath.Dir(m.statePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create SSH key state dir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".ssh_keys-*.json")
	if err != nil {
		return fmt.Errorf("create SSH key state temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod SSH key state: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write SSH key state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync SSH key state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close SSH key state: %w", err)
	}
	if err := os.Rename(tmpName, m.statePath); err != nil {
		return fmt.Errorf("replace SSH key state: %w", err)
	}
	return nil
}

// reconcileSSHAccount rewrites one authorized_keys file. It returns the number
// of lines added and removed plus the managed list for the next state save.
func reconcileSSHAccount(account sshAccount, desired, managed []string) (added, removed int, nextManaged []string, err error) {
	if account.Home == "" {
		return 0, 0, managed, fmt.Errorf("no home directory")
	}

	path := filepath.Join(account.Home, ".ssh", "authorized_keys")
	data, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return 0, 0, managed, fmt.Errorf("read %s: %w", path, readErr)
	}

	desired = uniqueStrings(desired)
	desiredSet := make(map[string]struct{}, len(desired))
	for _, key := range desired {
		desiredSet[key] = struct{}{}
	}
	// Track how many matching lines this daemon installed. A user may append
	// an identical line manually, so removal must delete only our count and
	// leave the manual duplicate in place.
	managedCounts := make(map[string]int, len(managed))
	for _, key := range managed {
		managedCounts[key]++
	}

	lines := splitAuthorizedKeyLines(string(data))
	kept := make([]string, 0, len(lines)+len(desired))
	present := make(map[string]struct{}, len(lines)+len(desired))
	for _, line := range lines {
		key := strings.TrimSpace(line)
		if key == "" {
			continue
		}
		if count := managedCounts[key]; count > 0 {
			if _, stillDesired := desiredSet[key]; !stillDesired {
				managedCounts[key] = count - 1
				removed++
				continue
			}
		}
		kept = append(kept, line)
		present[key] = struct{}{}
	}

	appended := make(map[string]struct{})
	for _, key := range desired {
		if _, ok := present[key]; ok {
			continue
		}
		kept = append(kept, key)
		present[key] = struct{}{}
		appended[key] = struct{}{}
		added++
	}

	nextManaged = make([]string, 0, len(managed)+len(desired))
	accounted := make(map[string]struct{}, len(desired))
	for _, key := range managed {
		if _, stillDesired := desiredSet[key]; !stillDesired {
			continue
		}
		if managedCounts[key] <= 0 {
			continue
		}
		nextManaged = append(nextManaged, key)
		accounted[key] = struct{}{}
		managedCounts[key]--
	}
	for _, key := range desired {
		if _, wasAdded := appended[key]; !wasAdded {
			continue
		}
		if _, ok := accounted[key]; ok {
			continue
		}
		nextManaged = append(nextManaged, key)
	}
	sort.Strings(nextManaged)

	if added == 0 && removed == 0 {
		return 0, 0, nextManaged, nil
	}

	sshDir := filepath.Join(account.Home, ".ssh")
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		return 0, 0, managed, fmt.Errorf("create %s: %w", sshDir, err)
	}
	if err := os.Chmod(sshDir, 0700); err != nil {
		return 0, 0, managed, fmt.Errorf("chmod %s: %w", sshDir, err)
	}
	if err := os.Chown(sshDir, account.UID, account.GID); err != nil {
		return 0, 0, managed, fmt.Errorf("chown %s: %w", sshDir, err)
	}
	if err := writeAuthorizedKeys(account, path, kept); err != nil {
		return 0, 0, managed, err
	}
	return added, removed, nextManaged, nil
}

func writeAuthorizedKeys(account sshAccount, path string, lines []string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".authorized_keys-*")
	if err != nil {
		return fmt.Errorf("create temp authorized_keys: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp authorized_keys: %w", err)
	}
	if err := tmp.Chown(account.UID, account.GID); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chown temp authorized_keys: %w", err)
	}

	content := strings.Join(lines, "\n")
	if content != "" {
		content += "\n"
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

func splitAuthorizedKeyLines(data string) []string {
	if strings.TrimSpace(data) == "" {
		return nil
	}
	return strings.Split(strings.ReplaceAll(data, "\r\n", "\n"), "\n")
}

func parseSSHKeySyncParams(params map[string]any) (uint64, []SSHKeySyncKey, error) {
	rawVersion, ok := params["version"]
	if !ok {
		return 0, nil, fmt.Errorf("ssh key sync version is required")
	}
	version, err := uintParam(rawVersion)
	if err != nil {
		return 0, nil, fmt.Errorf("invalid ssh key sync version: %w", err)
	}
	if version == 0 {
		return 0, nil, fmt.Errorf("ssh key sync version must be greater than zero")
	}

	rawKeys, ok := params["keys"]
	if !ok || rawKeys == nil {
		return 0, nil, fmt.Errorf("ssh key sync keys are required")
	}
	data, err := json.Marshal(rawKeys)
	if err != nil {
		return 0, nil, fmt.Errorf("encode ssh key sync keys: %w", err)
	}
	var keys []SSHKeySyncKey
	if err := json.Unmarshal(data, &keys); err != nil {
		return 0, nil, fmt.Errorf("decode ssh key sync keys: %w", err)
	}
	return version, keys, nil
}

func uintParam(value any) (uint64, error) {
	switch v := value.(type) {
	case uint64:
		return v, nil
	case uint:
		return uint64(v), nil
	case int:
		if v < 0 {
			return 0, fmt.Errorf("must not be negative")
		}
		return uint64(v), nil
	case int64:
		if v < 0 {
			return 0, fmt.Errorf("must not be negative")
		}
		return uint64(v), nil
	case float64:
		if v < 0 || v != float64(uint64(v)) {
			return 0, fmt.Errorf("must be a positive integer")
		}
		return uint64(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil || n < 0 {
			return 0, fmt.Errorf("must be a positive integer")
		}
		return uint64(n), nil
	default:
		return 0, fmt.Errorf("unsupported type %T", value)
	}
}

func normalizeSSHKeyList(keys []SSHKeySyncKey) ([]string, error) {
	if len(keys) > maxSSHKeysPerSync {
		return nil, fmt.Errorf("too many SSH keys in sync: %d (max %d)", len(keys), maxSSHKeysPerSync)
	}
	seen := make(map[string]struct{}, len(keys))
	desired := make([]string, 0, len(keys))
	for _, key := range keys {
		publicKey, err := normalizeSSHPublicKey(key.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("key %d: %w", key.ID, err)
		}
		if _, ok := seen[publicKey]; ok {
			continue
		}
		seen[publicKey] = struct{}{}
		desired = append(desired, publicKey)
	}
	return desired, nil
}

func normalizeSSHPublicKey(publicKey string) (string, error) {
	publicKey = strings.TrimSpace(publicKey)
	if publicKey == "" {
		return "", fmt.Errorf("public key is required")
	}
	if len(publicKey) > maxSSHKeyBytes {
		return "", fmt.Errorf("public key is too large (%d bytes)", len(publicKey))
	}
	fields := strings.Fields(publicKey)
	typeIndex := -1
	for i, field := range fields {
		if isSSHKeyType(field) {
			typeIndex = i
			break
		}
		if i >= 8 {
			break
		}
	}
	if typeIndex < 0 || typeIndex+1 >= len(fields) {
		return "", fmt.Errorf("invalid SSH public key format")
	}
	if _, err := base64.StdEncoding.DecodeString(fields[typeIndex+1]); err != nil {
		return "", fmt.Errorf("invalid SSH public key data: %w", err)
	}
	return publicKey, nil
}

func isSSHKeyType(field string) bool {
	switch field {
	case "ssh-rsa", "ssh-dss", "ssh-ed25519", "ssh-ed448",
		"ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521":
		return true
	}
	return strings.HasPrefix(field, "sk-ssh-") || strings.HasPrefix(field, "sk-ecdsa-")
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func appendUnique(values []string, value string) []string {
	return uniqueStrings(append(values, value))
}

func removeString(values []string, target string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value != target {
			out = append(out, value)
		}
	}
	return out
}
