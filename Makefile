IMAGE ?= golang:1.24-bookworm
UID   := $(shell id -u)
GID   := $(shell id -g)
DOCKER := docker run --rm --user "$(UID):$(GID)" -e HOME=/tmp \
	-e GOCACHE=/src/.dev/gocache -e GOMODCACHE=/src/.dev/gomodcache \
	-e GOFLAGS=-buildvcs=false \
	-v "$(CURDIR)":/src -w /src
GO     := $(DOCKER) $(IMAGE) go
VERSION ?= 2.0.0-dev

.PHONY: tidy build test vet openapi ui dev check

.dev/gocache:
	mkdir -p .dev/gocache .dev/gomodcache

tidy: .dev/gocache
	$(GO) mod tidy

build: .dev/gocache
	mkdir -p bin
	$(DOCKER) -e CGO_ENABLED=0 $(IMAGE) go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/diskyard ./cmd/diskyard
	$(DOCKER) -e CGO_ENABLED=0 $(IMAGE) go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/diskyardd ./cmd/diskyardd

test: .dev/gocache
	$(GO) test -race -count=1 ./...

vet: .dev/gocache
	$(GO) vet ./...
	$(DOCKER) $(IMAGE) sh -c 'test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }'

openapi: .dev/gocache
	$(GO) run ./cmd/diskyard openapi > ui/openapi.json

ui: openapi
	cd ui && npm install --no-audit --no-fund && npm run gen && npm run check && npm run build

dev: .dev/gocache
	mkdir -p .dev/v2
	$(DOCKER) -it -p 127.0.0.1:8480:8480 $(IMAGE) \
		go run ./cmd/diskyard dev --dir /src/.dev/v2 --listen 0.0.0.0:8480

check: vet test ui build
