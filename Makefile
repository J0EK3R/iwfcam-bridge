# Makefile - build, test and cross-compile iwfcam-bridge.
# Usage: make build | test | vet | fmt | cross | cross-vet | clean
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test vet fmt cross cross-vet clean

# Native static build into dist/.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/iwfcam-bridge ./cmd/iwfcam-bridge

# Vet + unit and integration tests with the race detector (loopback only).
test:
	go vet ./...
	$(MAKE) cross-vet
	go test -race -count=1 ./...

vet:
	go vet ./...

# Fail when any file is not gofmt-clean.
fmt:
	@test -z "$$(gofmt -l .)" || (gofmt -l .; exit 1)

# Static binaries (CGO_ENABLED=0) for the usual hosts: x86-64 VM / PC, Raspberry Pi 64 bit,
# Raspberry Pi 32 bit (armv7 and newer), Windows 10/11 x64, Android (Termux, command line).
CROSS_FLAGS := -trimpath -ldflags "$(LDFLAGS)"
cross:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build $(CROSS_FLAGS) -o dist/iwfcam-bridge-linux-amd64 ./cmd/iwfcam-bridge
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build $(CROSS_FLAGS) -o dist/iwfcam-bridge-linux-arm64 ./cmd/iwfcam-bridge
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build $(CROSS_FLAGS) -o dist/iwfcam-bridge-linux-arm ./cmd/iwfcam-bridge
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build $(CROSS_FLAGS) -o dist/iwfcam-bridge-windows-amd64.exe ./cmd/iwfcam-bridge
	GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build $(CROSS_FLAGS) -o dist/iwfcam-bridge-android-arm64 ./cmd/iwfcam-bridge

# go vet for the non-native targets (catches build-tag mistakes such as unix-only calls).
cross-vet:
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./...
	GOOS=android GOARCH=arm64 CGO_ENABLED=0 go vet ./...
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go vet ./...

# Remove build output.
clean:
	go clean
	rm -r dist
