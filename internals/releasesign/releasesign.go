package releasesign

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// ManifestAsset is the signed release manifest uploaded with every release.
	ManifestAsset = "release-manifest.json"
	// SignatureAsset is the detached Ed25519 signature for ManifestAsset.
	SignatureAsset = "release-manifest.json.sig"
)

// PublicKeyBase64 is embedded at build time with -ldflags. It accepts one key
// or a comma-separated list during a rotation, so a new release can trust both
// the old and the new key while operators switch signing keys.
var PublicKeyBase64 = ""

var (
	// ErrNoSigningKey means the binary was built without a release public key.
	// Self-update must fail closed in that case.
	ErrNoSigningKey = errors.New("no release signing public key is embedded")
	// ErrInvalidSignature means the manifest was not signed by an embedded key.
	ErrInvalidSignature = errors.New("release manifest signature is invalid")
)

// Manifest binds asset hashes to a release tag. Signing the tag prevents an
// attacker from replaying a valid manifest from an older release as a newer
// one.
type Manifest struct {
	Tag         string            `json:"tag"`
	GeneratedAt time.Time         `json:"generated_at"`
	Assets      map[string]string `json:"assets"`
}

// PublicKeys parses the embedded key list.
func PublicKeys() ([]ed25519.PublicKey, error) {
	raw := strings.TrimSpace(PublicKeyBase64)
	if raw == "" {
		return nil, ErrNoSigningKey
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	keys := make([]ed25519.PublicKey, 0, len(parts))
	for _, part := range parts {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(part))
		if err != nil {
			return nil, fmt.Errorf("decode release public key: %w", err)
		}
		if len(decoded) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("release public key must be %d bytes, got %d", ed25519.PublicKeySize, len(decoded))
		}
		keys = append(keys, ed25519.PublicKey(decoded))
	}
	if len(keys) == 0 {
		return nil, ErrNoSigningKey
	}
	return keys, nil
}

// VerifyManifest checks the detached signature, parses the manifest and makes
// sure it belongs to the expected release tag.
func VerifyManifest(manifestBytes, signature []byte, expectedTag string) (*Manifest, error) {
	keys, err := PublicKeys()
	if err != nil {
		return nil, err
	}
	if len(signature) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: signature length %d", ErrInvalidSignature, len(signature))
	}
	valid := false
	for _, key := range keys {
		if ed25519.Verify(key, manifestBytes, signature) {
			valid = true
			break
		}
	}
	if !valid {
		return nil, ErrInvalidSignature
	}

	var manifest Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("decode release manifest: %w", err)
	}
	if manifest.Tag == "" {
		return nil, errors.New("release manifest has no tag")
	}
	if manifest.Tag != expectedTag {
		return nil, fmt.Errorf("release manifest tag %q does not match release %q", manifest.Tag, expectedTag)
	}
	if len(manifest.Assets) == 0 {
		return nil, errors.New("release manifest has no assets")
	}
	return &manifest, nil
}

// Sign returns the Ed25519 signature for manifestBytes.
func Sign(manifestBytes []byte, key ed25519.PrivateKey) []byte {
	return ed25519.Sign(key, manifestBytes)
}

// EncodePrivateKey writes a private key as base64 for offline storage.
func EncodePrivateKey(key ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(key)
}

// DecodePrivateKey accepts a base64-encoded 32-byte seed or 64-byte key.
func DecodePrivateKey(encoded string) (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, fmt.Errorf("decode private key: %w", err)
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	default:
		return nil, fmt.Errorf("private key must be %d or %d bytes, got %d", ed25519.SeedSize, ed25519.PrivateKeySize, len(raw))
	}
}

// EncodePublicKey writes a public key as base64 for the build ldflags.
func EncodePublicKey(key ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(key)
}

// EncodeSignature writes a detached signature as base64 text.
func EncodeSignature(signature []byte) string {
	return base64.StdEncoding.EncodeToString(signature)
}

// DecodeSignature accepts base64 text or a raw 64-byte signature.
func DecodeSignature(data []byte) ([]byte, error) {
	trimmed := strings.TrimSpace(string(data))
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return decoded, nil
	}
	if len(data) == ed25519.SignatureSize {
		return data, nil
	}
	return nil, errors.New("signature is neither base64 nor a raw Ed25519 signature")
}

// ManifestFromChecksums builds a manifest from sha256sum output.
func ManifestFromChecksums(tag string, checksums []byte) (*Manifest, error) {
	assets := make(map[string]string)
	for _, line := range strings.Split(string(checksums), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("invalid checksum line %q", line)
		}
		hash := strings.ToLower(fields[0])
		if len(hash) != sha256HexLength {
			return nil, fmt.Errorf("invalid sha256 %q", hash)
		}
		if _, err := hex.DecodeString(hash); err != nil {
			return nil, fmt.Errorf("invalid sha256 %q: %w", hash, err)
		}
		name := strings.TrimPrefix(fields[1], "*")
		if strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("asset name %q must not contain a path", name)
		}
		if _, exists := assets[name]; exists {
			return nil, fmt.Errorf("duplicate asset %q", name)
		}
		assets[name] = hash
	}
	if len(assets) == 0 {
		return nil, errors.New("checksums file has no assets")
	}
	return &Manifest{
		Tag:         tag,
		GeneratedAt: time.Now().UTC(),
		Assets:      assets,
	}, nil
}

// MarshalManifest serializes a manifest for signing.
func MarshalManifest(manifest *Manifest) ([]byte, error) {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

const sha256HexLength = 64
