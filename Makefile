.PHONY: build test lint clean build-all

# Two plugins live here: Sonarr & Radarr Requests in the root, and Silo
# Requests in silo-requests. Each has its own manifest and version.
BINARY=plugin
REQUESTS_BINARY=silo-requests/plugin
PLATFORMS=linux/amd64 linux/arm64 darwin/arm64 freebsd/amd64 freebsd/arm64
VERSION ?= $(shell git describe --tags --always --match 'v*' 2>/dev/null | sed 's/^v//')
REQUESTS_VERSION ?= $(shell sed -n 's/^  "version": "\(.*\)",$$/\1/p' silo-requests/manifest.json)
LDFLAGS=-s -w -X main.version=$(VERSION)
REQUESTS_LDFLAGS=-s -w -X main.version=$(REQUESTS_VERSION)

build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) .
	go build -trimpath -ldflags="$(REQUESTS_LDFLAGS)" -o $(REQUESTS_BINARY) ./silo-requests

test:
	go test ./...

lint:
	golangci-lint run ./...

clean:
	rm -f $(BINARY) $(REQUESTS_BINARY)

build-all:
	@mkdir -p dist/silo-requests
	@for platform in $(PLATFORMS); do \
		target=$(BINARY)-$${platform%%/*}-$${platform##*/}; \
		GOOS=$${platform%%/*} GOARCH=$${platform##*/} CGO_ENABLED=0 \
		go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$$target . || exit 1; \
		GOOS=$${platform%%/*} GOARCH=$${platform##*/} CGO_ENABLED=0 \
		go build -trimpath -ldflags="$(REQUESTS_LDFLAGS)" -o dist/silo-requests/$$target ./silo-requests || exit 1; \
	done
