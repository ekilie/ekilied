package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"flag"
	"fmt"
	"os"

	"github.com/ekilie/ekilied/internals/releasesign"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "keygen":
		keygen(os.Args[2:])
	case "pubkey":
		pubkey(os.Args[2:])
	case "manifest":
		manifest(os.Args[2:])
	case "sign":
		sign(os.Args[2:])
	case "verify":
		verify(os.Args[2:])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `usage: release-sign <command> [flags]

Commands:
  keygen   Generate an Ed25519 release signing key
  pubkey   Print the base64 public key for a private key
  manifest Build a release manifest from checksums.txt
  sign     Sign release-manifest.json
  verify   Verify a signed release manifest
`)
	os.Exit(2)
}

func keygen(args []string) {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	out := fs.String("out", "", "private key output path")
	force := fs.Bool("force", false, "overwrite an existing key")
	fs.Parse(args)
	if *out == "" {
		fatalf("keygen: -out is required")
	}
	if !*force {
		if _, err := os.Stat(*out); err == nil {
			fatalf("keygen: %s already exists (use -force to overwrite)", *out)
		}
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		fatalf("keygen: %v", err)
	}
	if err := os.WriteFile(*out, []byte(releasesign.EncodePrivateKey(priv)+"\n"), 0600); err != nil {
		fatalf("keygen: write key: %v", err)
	}
	fmt.Println(releasesign.EncodePublicKey(pub))
}

func pubkey(args []string) {
	fs := flag.NewFlagSet("pubkey", flag.ExitOnError)
	keyPath := fs.String("key", "", "private key path")
	fs.Parse(args)
	if *keyPath == "" {
		fatalf("pubkey: -key is required")
	}
	priv := readPrivateKey(*keyPath)
	fmt.Println(releasesign.EncodePublicKey(priv.Public().(ed25519.PublicKey)))
}

func manifest(args []string) {
	fs := flag.NewFlagSet("manifest", flag.ExitOnError)
	tag := fs.String("tag", "", "release tag")
	checksums := fs.String("checksums", "", "checksums.txt path")
	out := fs.String("out", "", "manifest output path")
	fs.Parse(args)
	if *tag == "" || *checksums == "" || *out == "" {
		fatalf("manifest: -tag, -checksums and -out are required")
	}
	data, err := os.ReadFile(*checksums)
	if err != nil {
		fatalf("manifest: read checksums: %v", err)
	}
	m, err := releasesign.ManifestFromChecksums(*tag, data)
	if err != nil {
		fatalf("manifest: %v", err)
	}
	encoded, err := releasesign.MarshalManifest(m)
	if err != nil {
		fatalf("manifest: %v", err)
	}
	if err := os.WriteFile(*out, encoded, 0644); err != nil {
		fatalf("manifest: write: %v", err)
	}
	fmt.Printf("wrote %s for %s (%d assets)\n", *out, *tag, len(m.Assets))
}

func sign(args []string) {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	keyPath := fs.String("key", "", "private key path")
	in := fs.String("in", "", "manifest path")
	out := fs.String("out", "", "signature output path")
	fs.Parse(args)
	if *keyPath == "" || *in == "" || *out == "" {
		fatalf("sign: -key, -in and -out are required")
	}
	priv := readPrivateKey(*keyPath)
	data, err := os.ReadFile(*in)
	if err != nil {
		fatalf("sign: read manifest: %v", err)
	}
	sig := releasesign.Sign(data, priv)
	if err := os.WriteFile(*out, []byte(releasesign.EncodeSignature(sig)+"\n"), 0644); err != nil {
		fatalf("sign: write signature: %v", err)
	}
	fmt.Printf("signed %s -> %s\n", *in, *out)
}

func verify(args []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	manifestPath := fs.String("manifest", "", "manifest path")
	sigPath := fs.String("sig", "", "signature path")
	tag := fs.String("tag", "", "expected release tag")
	pubkeyB64 := fs.String("pubkey", "", "public key (defaults to the embedded key)")
	fs.Parse(args)
	if *manifestPath == "" || *sigPath == "" || *tag == "" {
		fatalf("verify: -manifest, -sig and -tag are required")
	}
	saved := releasesign.PublicKeyBase64
	if *pubkeyB64 != "" {
		releasesign.PublicKeyBase64 = *pubkeyB64
	}
	defer func() { releasesign.PublicKeyBase64 = saved }()

	manifestBytes, err := os.ReadFile(*manifestPath)
	if err != nil {
		fatalf("verify: read manifest: %v", err)
	}
	sigBytes, err := os.ReadFile(*sigPath)
	if err != nil {
		fatalf("verify: read signature: %v", err)
	}
	sig, err := releasesign.DecodeSignature(sigBytes)
	if err != nil {
		fatalf("verify: %v", err)
	}
	m, err := releasesign.VerifyManifest(manifestBytes, sig, *tag)
	if err != nil {
		fatalf("verify: %v", err)
	}
	fmt.Printf("ok: %s (%d assets)\n", m.Tag, len(m.Assets))
}

func readPrivateKey(path string) ed25519.PrivateKey {
	data, err := os.ReadFile(path)
	if err != nil {
		fatalf("read private key: %v", err)
	}
	priv, err := releasesign.DecodePrivateKey(string(data))
	if err != nil {
		fatalf("decode private key: %v", err)
	}
	return priv
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
