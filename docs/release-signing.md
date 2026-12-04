# Release signing

Self-update runs as root, so the daemon only installs a release whose manifest
carries a valid Ed25519 signature from a key embedded in the running binary.
Checksums alone are not a security boundary: an attacker who controls the
release can replace the archive and its checksum together.

## What is signed

`make release` produces:

| Asset | Purpose |
|-------|---------|
| `ekilied-linux-amd64.tar.gz`, `ekilied-linux-arm64.tar.gz` | binaries |
| `checksums.txt` | human-readable hashes |
| `release-manifest.json` | release tag plus every asset hash |
| `release-manifest.json.sig` | detached Ed25519 signature over the manifest |

The daemon:

1. downloads the archive, manifest and signature
2. verifies the signature against every embedded public key
3. rejects a manifest whose `tag` does not match the release being installed
4. verifies the archive hash from the signed manifest
5. only then extracts, smoke-tests with `--version`, and swaps the binary

Any failure keeps the running binary in place and reports the update as failed.

## Bootstrap

The first release that embeds a public key must be installed out of band
(for example with the installer or SSH), because older daemons do not know
about signed manifests. After that release is running, every later update is
verified automatically.

## Keys

The private key is an offline release secret. It must never be committed,
pasted into CI logs, or copied to a server. Store it with `0600` permissions and
keep an encrypted backup outside the repository.

Generate a key:

```bash
make release-key
```

The default path is `~/.config/ekilied/release-signing.key`. The command prints
the base64 public key. To use another path:

```bash
go run ./cmd/release-sign keygen -out /secure/ekilied-release.key
go run ./cmd/release-sign pubkey -key /secure/ekilied-release.key
```

## Building a signed release

`make release` derives the public key from `SIGNING_KEY` and embeds it in the
binary before building:

```bash
make release VERSION=v0.2.0
```

`make release-all` does the same for all platforms. Both targets fail if the
key is missing, so an unsigned release cannot be published by accident.

A normal `make build` has no embedded key. That is intentional: development
binaries refuse to self-update instead of accepting unsigned artifacts.

To run the steps by hand:

```bash
make build-linux
make checksums
make manifest VERSION=v0.2.0
make sign
make publish VERSION=v0.2.0
```

## Rotating a key

The daemon accepts a comma-separated list of public keys, so a release can
trust both the old and the new key while servers move forward.

1. Generate the new key and keep it offline.
2. Build the transition release with both public keys:

   ```bash
   RELEASE_PUBLIC_KEY="<old-public-key>,<new-public-key>" make release
   ```

   Sign that release with the old private key. Servers that install it now
   trust both keys.
3. Build the next release with only the new public key, signed with the new
   private key.
4. Retire the old private key after the fleet has had time to install a
   release that trusts the new key.

`make release` uses the key at `SIGNING_KEY` for signing. During the transition,
keep signing with the old key while embedding both keys.

## If a key is compromised

1. Generate a new key immediately.
2. Publish a transition release that embeds the new public key and is signed
   with the old key. If the old key is already in attacker hands, this step is
   not trustworthy; use the out-of-band installer or SSH to replace the binary
   on affected hosts instead.
3. Disable auto-update on affected hosts until they run a binary that embeds
   the new key.
4. Rotate the GitHub release credentials and review the release history for
   unsigned or replayed artifacts.
5. Announce the rotation and the replacement release.

Never publish a release that embeds a key without a corresponding signed
manifest. A missing public key makes the daemon fail closed, which is the safe
state but stops automatic updates until a new binary is installed.
