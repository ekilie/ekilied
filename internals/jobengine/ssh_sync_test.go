package jobengine

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newSSHManagerForTest(t *testing.T) (*sshKeyManager, sshAccount, string) {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0755); err != nil {
		t.Fatal(err)
	}
	account := sshAccount{
		Name: "forge",
		UID:  os.Getuid(),
		GID:  os.Getgid(),
		Home: home,
	}
	statePath := filepath.Join(base, "state", "ssh_keys.json")
	manager := newSSHKeyManager(statePath, func() []sshAccount { return []sshAccount{account} })
	return manager, account, statePath
}

func readAuthorizedKeys(t *testing.T, account sshAccount) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(account.Home, ".ssh", "authorized_keys"))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return string(data)
}

func writeAuthorizedKeysForTest(t *testing.T, account sshAccount, content string) {
	t.Helper()
	dir := filepath.Join(account.Home, ".ssh")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "authorized_keys"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertKeyPresent(t *testing.T, file, key string) {
	t.Helper()
	for line := range strings.SplitSeq(file, "\n") {
		if strings.TrimSpace(line) == key {
			return
		}
	}
	t.Fatalf("key %q not present in authorized_keys:\n%s", key, file)
}

func assertKeyAbsent(t *testing.T, file, key string) {
	t.Helper()
	for line := range strings.SplitSeq(file, "\n") {
		if strings.TrimSpace(line) == key {
			t.Fatalf("key %q still present in authorized_keys:\n%s", key, file)
		}
	}
}

const (
	testKeyA = "ssh-ed25519 QUJDAAAAA3NoLWVk test-a@example"
	testKeyB = "ssh-ed25519 REVGAAAAA3NoLWVk test-b@example"
	testKeyM = "ssh-ed25519 TUFOVUFMAAAAA3No manual@example"
)

func TestSSHKeySyncPreservesManualKeysAndRemovesUnassigned(t *testing.T) {
	manager, account, _ := newSSHManagerForTest(t)
	writeAuthorizedKeysForTest(t, account, testKeyM+"\n")

	result, err := manager.Sync(1, []SSHKeySyncKey{{ID: 1, PublicKey: testKeyA}})
	if err != nil {
		t.Fatalf("sync v1: %v", err)
	}
	if !result.Applied || result.Version != 1 || result.Added != 1 {
		t.Fatalf("sync v1 result = %+v", result)
	}
	file := readAuthorizedKeys(t, account)
	assertKeyPresent(t, file, testKeyM)
	assertKeyPresent(t, file, testKeyA)

	result, err = manager.Sync(2, nil)
	if err != nil {
		t.Fatalf("sync v2: %v", err)
	}
	if result.Removed != 1 {
		t.Fatalf("sync v2 removed = %d, want 1", result.Removed)
	}
	file = readAuthorizedKeys(t, account)
	assertKeyPresent(t, file, testKeyM)
	assertKeyAbsent(t, file, testKeyA)
}

func TestSSHKeySyncPreservesManualDuplicateOfManagedKey(t *testing.T) {
	manager, account, _ := newSSHManagerForTest(t)
	if _, err := manager.Sync(1, []SSHKeySyncKey{{ID: 1, PublicKey: testKeyA}}); err != nil {
		t.Fatalf("sync v1: %v", err)
	}

	// The user appends the exact same line manually after the daemon installs it.
	path := filepath.Join(account.Home, ".ssh", "authorized_keys")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(testKeyA + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := manager.Sync(2, nil); err != nil {
		t.Fatalf("sync v2: %v", err)
	}
	file := readAuthorizedKeys(t, account)
	if got := strings.Count(file, testKeyA); got != 1 {
		t.Fatalf("identical key appears %d times after removal, want the manual copy only:\n%s", got, file)
	}
}

func TestSSHKeySyncIgnoresStaleVersion(t *testing.T) {
	manager, account, _ := newSSHManagerForTest(t)
	if _, err := manager.Sync(5, []SSHKeySyncKey{{ID: 1, PublicKey: testKeyA}}); err != nil {
		t.Fatalf("sync v5: %v", err)
	}

	result, err := manager.Sync(4, nil)
	if err != nil {
		t.Fatalf("stale sync: %v", err)
	}
	if !result.Stale || result.Applied || result.Version != 5 {
		t.Fatalf("stale result = %+v", result)
	}
	assertKeyPresent(t, readAuthorizedKeys(t, account), testKeyA)
}

func TestSSHKeySyncConcurrentOutOfOrderEndsAtLatestVersion(t *testing.T) {
	manager, account, _ := newSSHManagerForTest(t)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := manager.Sync(1, []SSHKeySyncKey{{ID: 1, PublicKey: testKeyA}}); err != nil {
			t.Errorf("sync v1: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := manager.Sync(2, []SSHKeySyncKey{{ID: 2, PublicKey: testKeyB}}); err != nil {
			t.Errorf("sync v2: %v", err)
		}
	}()
	wg.Wait()

	file := readAuthorizedKeys(t, account)
	assertKeyPresent(t, file, testKeyB)
	assertKeyAbsent(t, file, testKeyA)
}

func TestSSHKeySyncRemoveThenAssignEndsPresent(t *testing.T) {
	manager, account, _ := newSSHManagerForTest(t)
	if _, err := manager.Sync(1, []SSHKeySyncKey{{ID: 1, PublicKey: testKeyA}}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Sync(2, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Sync(3, []SSHKeySyncKey{{ID: 1, PublicKey: testKeyA}}); err != nil {
		t.Fatal(err)
	}
	assertKeyPresent(t, readAuthorizedKeys(t, account), testKeyA)
}

func TestSSHKeyLegacyRemovePreservesManualKeyAndRemovesManagedKey(t *testing.T) {
	manager, account, _ := newSSHManagerForTest(t)
	writeAuthorizedKeysForTest(t, account, testKeyM+"\n")

	if err := manager.Add(testKeyA); err != nil {
		t.Fatalf("legacy add: %v", err)
	}
	if err := manager.Remove(testKeyM); err != nil {
		t.Fatalf("legacy remove manual: %v", err)
	}
	assertKeyPresent(t, readAuthorizedKeys(t, account), testKeyM)

	if err := manager.Remove(testKeyA); err != nil {
		t.Fatalf("legacy remove managed: %v", err)
	}
	assertKeyAbsent(t, readAuthorizedKeys(t, account), testKeyA)
}

func TestSSHKeyStateSurvivesManagerRestart(t *testing.T) {
	manager, account, statePath := newSSHManagerForTest(t)
	if _, err := manager.Sync(7, []SSHKeySyncKey{{ID: 1, PublicKey: testKeyA}}); err != nil {
		t.Fatal(err)
	}

	restarted := newSSHKeyManager(statePath, func() []sshAccount { return []sshAccount{account} })
	result, err := restarted.Sync(6, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Stale || result.Version != 7 {
		t.Fatalf("restarted stale result = %+v", result)
	}
	assertKeyPresent(t, readAuthorizedKeys(t, account), testKeyA)
}

func TestSSHKeySyncRejectsInvalidPayload(t *testing.T) {
	manager, _, _ := newSSHManagerForTest(t)
	if _, err := manager.Sync(0, nil); err == nil {
		t.Fatal("version zero must be rejected")
	}
	if _, err := manager.Sync(1, []SSHKeySyncKey{{ID: 1, PublicKey: "not-a-key"}}); err == nil {
		t.Fatal("malformed key must be rejected")
	}
}

func TestParseSSHKeySyncParams(t *testing.T) {
	version, keys, err := parseSSHKeySyncParams(map[string]any{
		"version": float64(42),
		"keys": []any{
			map[string]any{"id": float64(8), "public_key": testKeyA},
		},
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if version != 42 || len(keys) != 1 || keys[0].ID != 8 || keys[0].PublicKey != testKeyA {
		t.Fatalf("parsed version/keys = %d/%+v", version, keys)
	}

	if _, _, err := parseSSHKeySyncParams(map[string]any{"keys": []any{}}); err == nil {
		t.Fatal("missing version must fail")
	}
	if _, _, err := parseSSHKeySyncParams(map[string]any{"version": float64(1)}); err == nil {
		t.Fatal("missing keys must fail")
	}
}
