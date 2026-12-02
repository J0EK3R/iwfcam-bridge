# Makefile - build, test and cross-compile iwfcam-bridge.
# Usage: make build | test | vet | fmt | cross | clean
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test vet fmt cross clean

# Native static build into dist/.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/iwfcam-bridge ./cmd/iwfcam-bridge

# Vet + unit and integration tests with the race detector (loopback only).
test:
	go vet ./...
	go test -race -count=1 ./...

vet:
	go vet ./...

# Fail when any file is not gofmt-clean.
fmt:
	@test -z "$$(gofmt -l .)" || (gofmt -l .; exit 1)

# Static binaries for the usual go2rtc hosts (x86-64 VM, Raspberry Pi / HA OS).
cross:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/iwfcam-bridge-linux-amd64 ./cmd/iwfcam-bridge
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/iwfcam-bridge-linux-arm64 ./cmd/iwfcam-bridge

# Remove build output.
clean:
	go clean
	rm -r dist
