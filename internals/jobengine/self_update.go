package jobengine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ekilie/ekilied/internals/releasesign"
)

// ErrUpdateInProgress is returned by SelfUpdate when another update (from the
// 24h auto-update ticker, a control-plane self_update job, or the --update
// flag) is already running. Callers should treat it as "skip", not "fail".
var ErrUpdateInProgress = errors.New("self-update already in progress")

// updateInProgress guards the binary swap dance (backup, rename, restore) so
// two callers can never interleave. Callers that lose the race get
// ErrUpdateInProgress instead of a spurious rename failure.
var updateInProgress atomic.Bool

type GitHubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// compareVersions compares two semver strings (e.g. "1.2.3", "v2.0.0").
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
func compareVersions(a, b string) int {
	a = strings.TrimPrefix(a, "v")
	b = strings.TrimPrefix(b, "v")
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")

	maxLen := max(len(bParts), len(aParts))

	for i := 0; i < maxLen; i++ {
		var aNum, bNum int
		if i < len(aParts) {
			aNum, _ = strconv.Atoi(aParts[i])
		}
		if i < len(bParts) {
			bNum, _ = strconv.Atoi(bParts[i])
		}
		if aNum > bNum {
			return 1
		}
		if aNum < bNum {
			return -1
		}
	}
	return 0
}

// CheckForUpdate checks GitHub Releases for a newer version.
// Returns the latest release if an update is available, nil if up to date.
func CheckForUpdate(repo, currentVersion string) (*GitHubRelease, bool, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ekilied/"+currentVersion)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("github api: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == 404 {
		return nil, false, nil
	}
	if resp.StatusCode != 200 {
		return nil, false, fmt.Errorf("github api: HTTP %d", resp.StatusCode)
	}

	var release GitHubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, false, fmt.Errorf("decode: %w", err)
	}
	if release.TagName == "" {
		return nil, false, nil
	}

	// Use semver comparison to avoid downgrades
	if compareVersions(release.TagName, currentVersion) <= 0 {
		return nil, false, nil
	}

	return &release, true, nil
}

// SelfUpdate downloads the latest binary, verifies checksum, and replaces itself.
// The caller is responsible for triggering the restart (e.g. via systemctl)
// AFTER completing the job report, to ensure the control plane gets the result.
//
// Only one update may run at a time: concurrent callers (auto-update ticker,
// control-plane job, --update flag) receive ErrUpdateInProgress and must skip.
func SelfUpdate(repo string, release *GitHubRelease) error {
	if !updateInProgress.CompareAndSwap(false, true) {
		return ErrUpdateInProgress
	}
	defer updateInProgress.Store(false)

	// Refuse before any download: a binary without an embedded key cannot
	// authenticate a release and must never install one.
	if _, err := releasesign.PublicKeys(); err != nil {
		return fmt.Errorf("self-update disabled: %w", err)
	}

	platform := fmt.Sprintf("%s-%s", runtime.GOOS, runtime.GOARCH)

	// Find the archive and the signed manifest for this release.
	var archiveURL, archiveName, manifestURL, signatureURL string
	for _, asset := range release.Assets {
		switch {
		case strings.Contains(asset.Name, platform) && strings.HasSuffix(asset.Name, ".tar.gz"):
			archiveURL = asset.BrowserDownloadURL
			archiveName = asset.Name
		case asset.Name == releasesign.ManifestAsset:
			manifestURL = asset.BrowserDownloadURL
		case asset.Name == releasesign.SignatureAsset:
			signatureURL = asset.BrowserDownloadURL
		}
	}
	if archiveURL == "" {
		return fmt.Errorf("no binary found for %s in release %s", platform, release.TagName)
	}
	if !validAssetName(archiveName) {
		return fmt.Errorf("invalid release asset name %q", archiveName)
	}
	if manifestURL == "" || signatureURL == "" {
		return fmt.Errorf("release %s is not signed: missing %s or %s", release.TagName, releasesign.ManifestAsset, releasesign.SignatureAsset)
	}

	tmpDir, err := os.MkdirTemp("", "ekilied-update-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	archivePath := filepath.Join(tmpDir, archiveName)
	manifestPath := filepath.Join(tmpDir, releasesign.ManifestAsset)
	signaturePath := filepath.Join(tmpDir, releasesign.SignatureAsset)
	log.Printf("[update] downloading %s ...", archiveURL)

	if err := downloadFile(archivePath, archiveURL); err != nil {
		return fmt.Errorf("download archive: %w", err)
	}
	if err := downloadFile(manifestPath, manifestURL); err != nil {
		return fmt.Errorf("download release manifest: %w", err)
	}
	if err := downloadFile(signaturePath, signatureURL); err != nil {
		return fmt.Errorf("download release signature: %w", err)
	}

	log.Printf("[update] verifying release signature...")
	if _, err := verifyRelease(archivePath, manifestPath, signaturePath, archiveName, release.TagName); err != nil {
		return err
	}
	log.Printf("[update] release signature and archive hash verified")

	// Extract the binary
	extractDir := filepath.Join(tmpDir, "out")
	os.MkdirAll(extractDir, 0755)

	extractCmd := exec.Command("tar", "-xzf", archivePath, "-C", extractDir)
	if out, err := extractCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("extract: %s: %w", string(out), err)
	}

	binaryPath := filepath.Join(extractDir, "ekilied")
	if _, err := os.Stat(binaryPath); os.IsNotExist(err) {
		return fmt.Errorf("extracted binary not found at %s", binaryPath)
	}

	// Verify the new binary runs
	verifyOut, err := exec.Command(binaryPath, "--version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("new binary verification failed: %s: %w", string(verifyOut), err)
	}
	log.Printf("[update] new binary verified: %s", strings.TrimSpace(string(verifyOut)))

	// Replace the running binary
	selfPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("get executable path: %w", err)
	}

	if err := replaceBinary(selfPath, binaryPath); err != nil {
		return err
	}

	log.Printf("[update] updated: %s → %s", release.TagName, selfPath)

	return nil
}

// replaceBinary installs newBinaryPath as selfPath. The new binary is copied
// into a temporary file next to the target before the final rename, because
// rename(2) cannot cross filesystems: /tmp is often tmpfs while /usr/local/bin
// lives on the root filesystem.
func replaceBinary(selfPath, newBinaryPath string) error {
	targetDir := filepath.Dir(selfPath)
	staged, err := os.CreateTemp(targetDir, ".ekilied-update-*")
	if err != nil {
		return fmt.Errorf("stage new binary in %s: %w", targetDir, err)
	}
	stagedPath := staged.Name()
	defer os.Remove(stagedPath) // no-op after a successful rename

	src, err := os.Open(newBinaryPath)
	if err != nil {
		staged.Close()
		return fmt.Errorf("open new binary: %w", err)
	}
	if _, err := io.Copy(staged, src); err != nil {
		src.Close()
		staged.Close()
		return fmt.Errorf("copy new binary: %w", err)
	}
	if err := src.Close(); err != nil {
		staged.Close()
		return fmt.Errorf("close new binary: %w", err)
	}
	if err := staged.Sync(); err != nil {
		staged.Close()
		return fmt.Errorf("sync new binary: %w", err)
	}
	if err := staged.Close(); err != nil {
		return fmt.Errorf("close staged binary: %w", err)
	}
	if err := os.Chmod(stagedPath, 0755); err != nil {
		return fmt.Errorf("chmod staged binary: %w", err)
	}
	// Release archives store the build user's uid, which on target hosts can
	// map to a non-root account. This binary runs as root, so only root should
	// own it afterwards.
	if os.Geteuid() == 0 {
		if err := os.Chown(stagedPath, 0, 0); err != nil {
			log.Printf("[update] warning: could not chown %s to root: %v", stagedPath, err)
		}
	}

	backupPath := selfPath + ".bak"
	if err := os.Remove(backupPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove old backup: %w", err)
	}
	if err := os.Rename(selfPath, backupPath); err != nil {
		return fmt.Errorf("backup current binary: %w", err)
	}
	if err := syncDir(targetDir); err != nil {
		log.Printf("[update] warning: could not sync %s after backup: %v", targetDir, err)
	}
	if err := os.Rename(stagedPath, selfPath); err != nil {
		if restoreErr := os.Rename(backupPath, selfPath); restoreErr != nil {
			return fmt.Errorf("replace binary: %w (restore backup: %v)", err, restoreErr)
		}
		return fmt.Errorf("replace binary: %w", err)
	}
	if err := syncDir(targetDir); err != nil {
		log.Printf("[update] warning: could not sync %s after swap: %v", targetDir, err)
	}
	return nil
}

func downloadFile(dst, url string) error {
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, resp.Body)
	return err
}

// validAssetName rejects path separators so a compromised GitHub API response
// cannot make the updater write outside its temp directory.
func validAssetName(name string) bool {
	return name != "" && filepath.Base(name) == name && !strings.ContainsAny(name, `/\`)
}

// verifyRelease verifies the manifest signature, binds it to the release tag
// and then checks the archive hash from the signed manifest. It returns only
// after every check passes, so the caller never smoke-tests or installs an
// unverified binary.
func verifyRelease(archivePath, manifestPath, signaturePath, archiveName, expectedTag string) (*releasesign.Manifest, error) {
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read release manifest: %w", err)
	}
	signatureBytes, err := os.ReadFile(signaturePath)
	if err != nil {
		return nil, fmt.Errorf("read release signature: %w", err)
	}
	signature, err := releasesign.DecodeSignature(signatureBytes)
	if err != nil {
		return nil, fmt.Errorf("decode release signature: %w", err)
	}
	manifest, err := releasesign.VerifyManifest(manifestBytes, signature, expectedTag)
	if err != nil {
		return nil, fmt.Errorf("release signature: %w", err)
	}
	expectedHash, ok := manifest.Assets[archiveName]
	if !ok {
		return nil, fmt.Errorf("release manifest does not cover %s", archiveName)
	}
	if err := verifySHA256(archivePath, expectedHash); err != nil {
		return nil, fmt.Errorf("archive hash: %w", err)
	}
	return manifest, nil
}

// verifySHA256 streams the archive through sha256 and compares it with the
// signed manifest entry.
func verifySHA256(path, expected string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(actual, strings.TrimSpace(expected)) {
		return fmt.Errorf("expected %s, got %s", expected, actual)
	}
	return nil
}

// syncDir flushes directory entries so a crash after the rename does not lose
// the backup or the new binary.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
