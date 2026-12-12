IMAGE ?= golang:1.27-bookworm
UID   := $(shell id -u)
GID   := $(shell id -g)
DOCKER := docker run --rm --user "$(UID):$(GID)" -e HOME=/tmp \
	-e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
	-e GOFLAGS=-buildvcs=false \
	-v "$(CURDIR)":/src -w /src
GO     := $(DOCKER) $(IMAGE) go
VERSION ?= 2.0.0-dev
ARCH    ?= amd64

.PHONY: tidy build test vet vuln openapi ui dev integration package package-arch check

.dev/gocache:
	mkdir -p .dev/gocache .dev/gomodcache

tidy: .dev/gocache
	$(GO) mod tidy

build: .dev/gocache
	mkdir -p bin
	$(DOCKER) -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=$(ARCH) $(IMAGE) go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/diskyard ./cmd/diskyard
	$(DOCKER) -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=$(ARCH) $(IMAGE) go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/diskyardd ./cmd/diskyardd

test: .dev/gocache
	$(GO) test -race -count=1 ./...

vet: .dev/gocache
	$(GO) vet ./...
	$(DOCKER) $(IMAGE) sh -c 'test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }'

openapi: .dev/gocache
	$(GO) run ./cmd/diskyard openapi > ui/openapi.json

ui: openapi
	cd ui && npm ci --no-audit --no-fund && npm run gen && npm run check && npm test && npm run build

dev: .dev/gocache
	mkdir -p .dev/v2
	$(DOCKER) -it -p 127.0.0.1:8480:8480 $(IMAGE) \
		go run ./cmd/diskyard dev --dir /src/.dev/v2 --listen 0.0.0.0:8480

integration: build
	bash test/v1_upgrade_test.sh
	bash test/integration.sh
	bash test/package_removal.sh

package: ui build
	rm -rf dist/deb
	mkdir -p dist/deb/DEBIAN dist/deb/usr/local/bin dist/deb/lib/systemd/system dist/deb/etc/diskyard
	sed -e 's/^Architecture:.*/Architecture: $(ARCH)/' -e 's/^Version:.*/Version: $(VERSION)/' packaging/deb/control > dist/deb/DEBIAN/control
	cp packaging/deb/conffiles dist/deb/DEBIAN/conffiles
	cp packaging/deb/postinst packaging/deb/prerm packaging/deb/postrm dist/deb/DEBIAN/
	chmod 0755 dist/deb/DEBIAN/postinst dist/deb/DEBIAN/prerm dist/deb/DEBIAN/postrm
	cp bin/diskyard bin/diskyardd dist/deb/usr/local/bin/
	cp packaging/diskyardd.service packaging/diskyard-web.service dist/deb/lib/systemd/system/
	cp packaging/diskyard.env packaging/agent.json dist/deb/etc/diskyard/
	chmod 0644 dist/deb/etc/diskyard/diskyard.env dist/deb/etc/diskyard/agent.json
	$(DOCKER) $(IMAGE) dpkg-deb --root-owner-group --build dist/deb dist/diskyard_$(VERSION)_$(ARCH).deb
	rm -rf dist/deb

# Build an Arch Linux package (.pkg.tar.*) via packaging/arch/PKGBUILD.
# Requires `makepkg` on an Arch Linux host or container; pass ARCH=arm64 on aarch64.
package-arch: ui build
	@command -v makepkg >/dev/null 2>&1 || { echo "error: makepkg not found (run 'make package-arch' on Arch Linux or in an Arch container)"; exit 1; }
	mkdir -p dist
	cd packaging/arch && PKGDEST="$(CURDIR)/dist" makepkg -fc --noconfirm

# Known vulnerabilities in the Go code that is actually reached (govulncheck)
# and in the UI's npm dependencies. Fails when either finds one.
vuln: .dev/gocache
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...
	cd ui && npm audit --audit-level=moderate

.PHONY: browser
browser: build
	cd ui && npm run test:browser

check: vet test vuln ui build integration browser
