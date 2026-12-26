IMAGE ?= golang:1.27-bookworm
UID   := $(shell id -u)
GID   := $(shell id -g)
DOCKER := docker run --rm --user "$(UID):$(GID)" -e HOME=/tmp \
	-e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
	-e GOFLAGS=-buildvcs=false \
	-v "$(CURDIR)":/src -w /src
GO     := $(DOCKER) $(IMAGE) go
NODE_IMAGE ?= node:22-bookworm-slim
NODE   := docker run --rm --user "$(UID):$(GID)" -e HOME=/tmp \
	-e npm_config_cache=/src/.dev/npm-cache -e npm_config_update_notifier=false \
	-v "$(CURDIR)":/src -w /src/ui $(NODE_IMAGE)
# packaging/version.sh: VERSION-dev, or the release a v* tag on HEAD names.
# RELEASE_TAG=vX.Y.Z[-PRE] builds that release.
VERSION ?= $(shell RELEASE_TAG='$(RELEASE_TAG)' packaging/version.sh)
DEB_VERSION = $(shell packaging/version.sh --deb $(VERSION))
ARCH    ?= amd64
BIN_DIR ?= bin
OUT_DIR ?= dist

.PHONY: tidy build test vet vuln openapi ui dev integration package deb package-test package-arch check release-artifacts release-test release-rehearsal version-test

.dev/gocache:
	mkdir -p .dev/gocache .dev/gomodcache

tidy: .dev/gocache
	$(GO) mod tidy

build: .dev/gocache
	$(GO) test -count=1 -run '^TestEmbeddedUIIsOneBuild$$' ./internal/web
	mkdir -p bin
	$(DOCKER) -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=$(ARCH) $(IMAGE) go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/diskyard ./cmd/diskyard
	$(DOCKER) -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=$(ARCH) $(IMAGE) go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/diskyardd ./cmd/diskyardd

test: .dev/gocache
	$(GO) test -race -count=1 -gcflags='modernc.org/...=-d=checkptr=0' ./...

vet: .dev/gocache
	$(GO) vet ./...
	$(DOCKER) $(IMAGE) sh -c 'test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }'

openapi: .dev/gocache
	$(GO) run ./cmd/diskyard openapi > ui/openapi.json

ui: openapi
	$(NODE) sh -c 'npm ci --no-audit --no-fund && npm run gen && npm run check && npm test && npm run build'

dev: .dev/gocache
	mkdir -p .dev/v2
	$(DOCKER) -it -p 127.0.0.1:8480:8480 $(IMAGE) \
		go run ./cmd/diskyard dev --dir /src/.dev/v2 --listen 0.0.0.0:8480

integration: build
	bash test/integration.sh
	bash test/package_removal.sh

package: ui build deb

# The .deb of the binaries in BIN_DIR, into OUT_DIR (both under this checkout).
deb: .dev/gocache
	mkdir -p $(OUT_DIR)
	$(DOCKER) $(IMAGE) bash packaging/deb/build.sh --version "$(VERSION)" --arch "$(ARCH)" --bin-dir "$(BIN_DIR)" --out-dir "$(OUT_DIR)"

package-test: package
	bash test/deb_clean_install.sh "dist/diskyard_$(DEB_VERSION)_$(ARCH).deb"

# Build the x86_64 Arch Linux package (.pkg.tar.*) from packaging/arch/PKGBUILD
# in an Arch Linux container.
package-arch: ui build
	bash packaging/arch/build.sh --version "$(VERSION)" --bin-dir bin --out-dir dist

# Known vulnerabilities in the Go code that is actually reached (govulncheck)
# and in the UI's npm dependencies. Fails when either finds one.
vuln: .dev/gocache
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...
	$(NODE) npm audit --audit-level=moderate

# Retakes the README's pictures from the demo server.
.PHONY: screenshots
screenshots: ui build
	cd ui && node e2e/screenshots.mjs

.PHONY: browser
browser: build
	cd ui && npm run test:browser

version-test:
	bash test/version_test.sh

check: vet test vuln version-test ui build integration browser

# Release: the files a release publishes, in dist/release (packaging/release.sh),
# then the tests they must pass (test/release_artifacts.sh), upgrading from the
# previous release (packaging/version.sh --previous). release-rehearsal is
# everything a v* tag runs on GitHub, up to creating the draft release:
#   make release-rehearsal RELEASE_TAG=v2.0.0-rc.1
release-artifacts: ui
	RELEASE_TAG='$(RELEASE_TAG)' bash packaging/release.sh

release-test:
	bash test/release_artifacts.sh --from "$$(bash packaging/build-ref-deb.sh "$$(packaging/version.sh --previous)" .dev/upgrade-from)"

release-rehearsal: check release-artifacts release-test
