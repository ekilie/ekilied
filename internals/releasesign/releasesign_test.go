package releasesign

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func testManifest(t *testing.T) (*Manifest, []byte) {
	t.Helper()
	manifest, err := ManifestFromChecksums("v1.2.3", []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  ekilied-linux-amd64.tar.gz\n"))
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	data, err := MarshalManifest(manifest)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return manifest, data
}

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return pub, priv
}

func TestVerifyManifestValid(t *testing.T) {
	pub, priv := testKey(t)
	PublicKeyBase64 = EncodePublicKey(pub)
	t.Cleanup(func() { PublicKeyBase64 = "" })

	manifest, data := testManifest(t)
	sig := Sign(data, priv)
	got, err := VerifyManifest(data, sig, "v1.2.3")
	if err != nil {
		t.Fatalf("VerifyManifest: %v", err)
	}
	if got.Tag != manifest.Tag {
		t.Fatalf("tag = %q, want %q", got.Tag, manifest.Tag)
	}
}

func TestVerifyManifestRejectsTamperedBytes(t *testing.T) {
	pub, priv := testKey(t)
	PublicKeyBase64 = EncodePublicKey(pub)
	t.Cleanup(func() { PublicKeyBase64 = "" })

	_, data := testManifest(t)
	sig := Sign(data, priv)

	// Attacker rewrites the manifest (for example with a new archive hash) but
	// cannot produce a matching signature.
	tampered := strings.Replace(string(data), "0123456789abcdef", "ffffffffffffffff", 1)
	if _, err := VerifyManifest([]byte(tampered), sig, "v1.2.3"); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("tampered manifest error = %v, want ErrInvalidSignature", err)
	}
}

func TestVerifyManifestRejectsWrongTag(t *testing.T) {
	pub, priv := testKey(t)
	PublicKeyBase64 = EncodePublicKey(pub)
	t.Cleanup(func() { PublicKeyBase64 = "" })

	_, data := testManifest(t)
	sig := Sign(data, priv)
	if _, err := VerifyManifest(data, sig, "v9.9.9"); err == nil {
		t.Fatal("manifest from another tag must be rejected")
	}
}

func TestVerifyManifestNoEmbeddedKey(t *testing.T) {
	PublicKeyBase64 = ""
	_, data := testManifest(t)
	if _, err := VerifyManifest(data, make([]byte, ed25519.SignatureSize), "v1.2.3"); !errors.Is(err, ErrNoSigningKey) {
		t.Fatalf("error = %v, want ErrNoSigningKey", err)
	}
}

func TestVerifyManifestSupportsKeyRotation(t *testing.T) {
	oldPub, _ := testKey(t)
	newPub, newPriv := testKey(t)
	PublicKeyBase64 = EncodePublicKey(oldPub) + "," + EncodePublicKey(newPub)
	t.Cleanup(func() { PublicKeyBase64 = "" })

	_, data := testManifest(t)
	sig := Sign(data, newPriv)
	if _, err := VerifyManifest(data, sig, "v1.2.3"); err != nil {
		t.Fatalf("dual-key verification failed: %v", err)
	}
}

func TestDecodeSignatureBase64(t *testing.T) {
	sig := make([]byte, ed25519.SignatureSize)
	encoded := base64.StdEncoding.EncodeToString(sig)
	got, err := DecodeSignature([]byte(encoded + "\n"))
	if err != nil {
		t.Fatalf("DecodeSignature: %v", err)
	}
	if string(got) != string(sig) {
		t.Fatal("decoded signature differs")
	}
}

func TestManifestFromChecksums(t *testing.T) {
	manifest, err := ManifestFromChecksums("v2.0.0", []byte(
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  ekilied-linux-amd64.tar.gz\n"+
			"abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789  *ekilied-linux-arm64.tar.gz\n",
	))
	if err != nil {
		t.Fatalf("ManifestFromChecksums: %v", err)
	}
	if manifest.Tag != "v2.0.0" {
		t.Fatalf("tag = %q", manifest.Tag)
	}
	hash, ok := manifest.Assets["ekilied-linux-arm64.tar.gz"]
	if !ok {
		t.Fatal("arm64 asset missing")
	}
	if strings.HasPrefix(hash, "*") || hash != strings.ToLower(hash) {
		t.Fatalf("hash was not normalized: %q", hash)
	}
}
