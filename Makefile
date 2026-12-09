# Go is not assumed on the host: every target runs in the official Go image,
# as the invoking user so nothing is left root-owned. The build cache lives in
# .dev/ (git-ignored) so repeated runs are fast.
IMAGE  ?= golang:1-bookworm
UID    := $(shell id -u)
GID    := $(shell id -g)
DOCKER := docker run --rm --user "$(UID):$(GID)" -e HOME=/tmp \
	-e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
	-e GOFLAGS=-buildvcs=false \
	-v "$(CURDIR)":/src -w /src
GO     := $(DOCKER) $(IMAGE) go
VERSION ?= dev
# Pinned so lint results do not change under us; run with go run so the tool
# never becomes a dependency in go.mod.
ERRCHECK := github.com/kisielk/errcheck@v1.30.0

.PHONY: build test vet lint integration dev ui check package package-test

.dev/gocache:
	mkdir -p $@ .dev/gomodcache

build: .dev/gocache
	$(DOCKER) -e CGO_ENABLED=0 $(IMAGE) go build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION)" -o diskyard ./cmd/diskyard

test: .dev/gocache
	$(GO) test ./...

vet: .dev/gocache
	$(GO) vet ./...
	$(DOCKER) $(IMAGE) sh -c 'test -z "$$(gofmt -l internal cmd test)" || { gofmt -l internal cmd test; exit 1; }'

lint: .dev/gocache
	$(DOCKER) $(IMAGE) sh -c 'go run $(ERRCHECK) -exclude errcheck_excludes.txt ./... && \
		go run $(ERRCHECK) -exclude errcheck_excludes.txt -tags integration ./test'

integration:
	./test/integration.sh

# Release files in dist/: tarballs, .deb and Arch packages for amd64 and
# arm64, and SHA256SUMS. Needs only Docker. VERSION must be a release
# number such as 1.2.3; see packaging/release/build.sh.
package:
	IMAGE="$(IMAGE)" ./packaging/release/build.sh "$(VERSION)"

# Installs and removes the packages in dist/ in fresh debian:12,
# ubuntu:24.04 and archlinux containers. Not part of check: it downloads
# distribution packages.
package-test:
	./test/packages.sh

# Serves on http://127.0.0.1:8480 with a fake host in .dev/run.
# Inside the container it must listen on all interfaces to be reachable
# through the published port, which is bound to loopback on the host.
dev: .dev/gocache
	mkdir -p .dev/run
	$(DOCKER) -it -p 127.0.0.1:8480:8480 \
		-e DISKYARD_DEV_PASSWORD $(IMAGE) \
		go run ./cmd/diskyard serve --dev /src/.dev/run --listen 0.0.0.0:8480

# Rebuilds the web UI from ui/ into internal/web/static, which the binary
# embeds and which is committed, so building the binary never needs Node.
NODE_IMAGE ?= node:24-bookworm
ui:
	docker run --rm --user "$(UID):$(GID)" -e HOME=/tmp -e npm_config_cache=/src/.dev/npm \
		-v "$(CURDIR)":/src -w /src/ui $(NODE_IMAGE) sh -c 'npm ci --no-audit --no-fund && npm run check && npm test && npm run build'

# Everything that must pass before a change is called done, short of the
# real-machine trial (test/proxmox-trial.sh): Go checks, the UI build, every
# browser recipe, and real Samba on three distributions.
check: vet test lint ui
	.claude/skills/verify-diskyard/all
	./test/integration.sh
