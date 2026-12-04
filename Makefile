.PHONY: all build build-all build-linux build-darwin clean test lint vuln run \
        deps release release-all publish checksums manifest sign release-key \
        check-signing-key

# ── Variables ────────────────────────────────────────────────────────────────
APP_NAME    := ekilied
MODULE      := github.com/ekilie/ekilied
LATEST_TAG  := $(shell git tag --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$$' | head -1)
NEXT_PATCH   = $(shell echo $(LATEST_TAG) | awk -F. '{printf "%s.%s.%d", $$1, $$2, $$3+1}')
VERSION     ?= $(if $(LATEST_TAG),$(NEXT_PATCH),v0.1.0)
COMMIT      := $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
BUILD_DATE  := $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')
# SIGNING_KEY is the offline Ed25519 release key. RELEASE_PUBLIC_KEY is derived
# from it for release builds and embedded with ldflags. Development builds have
# no embedded key, so their self-update fails closed.
SIGNING_KEY ?= $(HOME)/.config/ekilied/release-signing.key
BASE_LDFLAGS := -s -w \
	-X 'github.com/ekilie/ekilied/internals/config.Version=$(VERSION)' \
	-X 'github.com/ekilie/ekilied/internals/config.Commit=$(COMMIT)'
LDFLAGS     := $(BASE_LDFLAGS)
BUILD_FLAGS := -trimpath
BUILD_DIR   := ./build
CGO_ENABLED ?= 0
# Release archives are extracted by a root daemon on target hosts. Store root
# ownership so self-updates do not leave the binary owned by a build-machine
# uid that maps to a local account (for example ubuntu:ubuntu).
TAR         := tar --owner=root --group=root

# ── Development ───────────────────────────────────────────────────────────────
build:
	CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME) ./cmd/$(APP_NAME)

run: build
	./$(BUILD_DIR)/$(APP_NAME)

dev:
	go run ./cmd/$(APP_NAME)

deps:
	go mod tidy

test:
	go test -v -race -count=1 ./...

lint:
	go vet ./...

vuln:
	govulncheck ./...

clean:
	rm -rf $(BUILD_DIR)/

# ── Cross-platform builds ────────────────────────────────────────────────────
build-all: deps
	@echo "==> Building for all platforms ($(VERSION))..."
	mkdir -p $(BUILD_DIR)
	GOOS=linux   GOARCH=amd64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-linux-amd64   ./cmd/$(APP_NAME)
	GOOS=linux   GOARCH=arm64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-linux-arm64   ./cmd/$(APP_NAME)
	GOOS=darwin  GOARCH=amd64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-darwin-amd64  ./cmd/$(APP_NAME)
	GOOS=darwin  GOARCH=arm64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-darwin-arm64  ./cmd/$(APP_NAME)
	GOOS=windows GOARCH=amd64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-windows-amd64.exe ./cmd/$(APP_NAME)
	@echo "==> Packaging archives..."
	cd $(BUILD_DIR) && cp $(APP_NAME)-linux-amd64  $(APP_NAME) && $(TAR) -czf $(APP_NAME)-linux-amd64.tar.gz  $(APP_NAME) && rm $(APP_NAME)
	cd $(BUILD_DIR) && cp $(APP_NAME)-linux-arm64  $(APP_NAME) && $(TAR) -czf $(APP_NAME)-linux-arm64.tar.gz  $(APP_NAME) && rm $(APP_NAME)
	cd $(BUILD_DIR) && cp $(APP_NAME)-darwin-amd64 $(APP_NAME) && $(TAR) -czf $(APP_NAME)-darwin-amd64.tar.gz $(APP_NAME) && rm $(APP_NAME)
	cd $(BUILD_DIR) && cp $(APP_NAME)-darwin-arm64 $(APP_NAME) && $(TAR) -czf $(APP_NAME)-darwin-arm64.tar.gz $(APP_NAME) && rm $(APP_NAME)
	cd $(BUILD_DIR) && cp $(APP_NAME)-windows-amd64.exe $(APP_NAME).exe && zip $(APP_NAME)-windows-amd64.zip $(APP_NAME).exe && rm $(APP_NAME).exe
	@echo "==> Done! Binaries in $(BUILD_DIR)/"

build-linux: deps
	@echo "==> Building for Linux..."
	mkdir -p $(BUILD_DIR)
	GOOS=linux GOARCH=amd64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-linux-amd64 ./cmd/$(APP_NAME)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-linux-arm64 ./cmd/$(APP_NAME)
	cd $(BUILD_DIR) && cp $(APP_NAME)-linux-amd64 $(APP_NAME) && $(TAR) -czf $(APP_NAME)-linux-amd64.tar.gz $(APP_NAME) && rm $(APP_NAME)
	cd $(BUILD_DIR) && cp $(APP_NAME)-linux-arm64 $(APP_NAME) && $(TAR) -czf $(APP_NAME)-linux-arm64.tar.gz $(APP_NAME) && rm $(APP_NAME)

build-darwin: deps
	@echo "==> Building for macOS..."
	mkdir -p $(BUILD_DIR)
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-darwin-amd64 ./cmd/$(APP_NAME)
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=$(CGO_ENABLED) go build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-darwin-arm64 ./cmd/$(APP_NAME)
	cd $(BUILD_DIR) && cp $(APP_NAME)-darwin-amd64 $(APP_NAME) && $(TAR) -czf $(APP_NAME)-darwin-amd64.tar.gz $(APP_NAME) && rm $(APP_NAME)
	cd $(BUILD_DIR) && cp $(APP_NAME)-darwin-arm64 $(APP_NAME) && $(TAR) -czf $(APP_NAME)-darwin-arm64.tar.gz $(APP_NAME) && rm $(APP_NAME)

# ── SHA256 checksums ─────────────────────────────────────────────────────────
# Tolerates missing archive types (linux-only builds produce no .zip files).
checksums:
	@echo "==> Generating checksums..."
	cd $(BUILD_DIR) && shasum -a 256 *.tar.gz > checksums.txt; \
	if ls *.zip >/dev/null 2>&1; then shasum -a 256 *.zip >> checksums.txt; fi
	@cat $(BUILD_DIR)/checksums.txt

# ── Signed Release Manifest ──────────────────────────────────────────────────
# The manifest binds the release tag to the archive hashes. The detached
# Ed25519 signature is uploaded next to it and verified by the daemon before
# any update is installed.
manifest:
	@echo "==> Building release manifest for $(VERSION)..."
	go run ./cmd/release-sign manifest -tag "$(VERSION)" \
		-checksums "$(BUILD_DIR)/checksums.txt" \
		-out "$(BUILD_DIR)/$(RELEASE_MANIFEST)"

sign:
	@echo "==> Signing $(RELEASE_MANIFEST)..."
	go run ./cmd/release-sign sign -key "$(SIGNING_KEY)" \
		-in "$(BUILD_DIR)/$(RELEASE_MANIFEST)" \
		-out "$(BUILD_DIR)/$(RELEASE_MANIFEST).sig"

release-key:
	@mkdir -p "$(dir $(SIGNING_KEY))"
	go run ./cmd/release-sign keygen -out "$(SIGNING_KEY)"

check-signing-key:
	@test -f "$(SIGNING_KEY)" || { \
		echo "missing release signing key: $(SIGNING_KEY)"; \
		echo "create one with: make release-key"; \
		exit 1; \
	}
	@test -n "$(RELEASE_PUBLIC_KEY)" || { \
		echo "could not derive the release public key from $(SIGNING_KEY)"; \
		exit 1; \
	}

# ── GitHub Release ───────────────────────────────────────────────────────────
# ekilied is a Linux-only daemon, so `release` ships Linux builds only.
# Usage:
#   make release                              # auto-bump patch version (linux)
#   make release VERSION=v0.2.0               # specific version (linux)
#   make release VERSION=v0.2.0 FORCE=1       # overwrite existing (linux)
#   make release-all [VERSION=...] [FORCE=1]  # all platforms (linux, darwin, windows)
#
# A release key is required. During key rotation set RELEASE_PUBLIC_KEY to a
# comma-separated list of the old and new public keys.

RELEASE_MANIFEST := release-manifest.json
RELEASE_PUBLIC_KEY ?= $(shell go run ./cmd/release-sign pubkey -key "$(SIGNING_KEY)" 2>/dev/null)

release: LDFLAGS = $(BASE_LDFLAGS) -X 'github.com/ekilie/ekilied/internals/releasesign.PublicKeyBase64=$(RELEASE_PUBLIC_KEY)'
release: RELEASE_ASSETS = $(BUILD_DIR)/*.tar.gz $(BUILD_DIR)/checksums.txt \
	$(BUILD_DIR)/$(RELEASE_MANIFEST) $(BUILD_DIR)/$(RELEASE_MANIFEST).sig
release: check-signing-key clean build-linux publish

release-all: LDFLAGS = $(BASE_LDFLAGS) -X 'github.com/ekilie/ekilied/internals/releasesign.PublicKeyBase64=$(RELEASE_PUBLIC_KEY)'
release-all: RELEASE_ASSETS = $(BUILD_DIR)/*.tar.gz $(BUILD_DIR)/*.zip $(BUILD_DIR)/checksums.txt \
	$(BUILD_DIR)/$(RELEASE_MANIFEST) $(BUILD_DIR)/$(RELEASE_MANIFEST).sig
release-all: check-signing-key clean build-all publish

# Publishing always depends on a signed manifest, so a direct `make publish`
# cannot upload unsigned artifacts either.
publish: check-signing-key checksums manifest sign
	@echo "==> Tagging $(VERSION)..."
	git tag -f $(VERSION)
	git push origin $(VERSION) --force
ifdef FORCE
	@echo "==> Deleting existing release $(VERSION) (FORCE=1)..."
	-gh release delete $(VERSION) --yes --cleanup-tag 2>/dev/null || true
	@sleep 2
endif
	@echo "==> Creating GitHub release $(VERSION)..."
	gh release create $(VERSION) \
		--title "Ekilied $(VERSION)" \
		--generate-notes \
		$(RELEASE_ASSETS)
