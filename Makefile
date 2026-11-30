# TUPAC build orchestration. Most targets work on Linux (CI); `vmm`, `sign` and `install`
# need macOS with Xcode command line tools.

GO        ?= go
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT    ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS   := -s -w -X github.com/swissmarley/tupac/internal/version.Version=$(VERSION) -X github.com/swissmarley/tupac/internal/version.Commit=$(COMMIT)
BIN       := bin
PREFIX    ?= /usr/local

.PHONY: all build cli agents vmm bar sign install test test-race test-qemu proto lint clean kernel

all: build

## build: CLI for the host + guest agents (+ tupac-vmm on macOS)
build: cli agents
ifeq ($(shell uname -s),Darwin)
build: vmm sign
endif

cli:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/tupac ./cmd/tupac
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/tupacd ./cmd/tupacd

## agents: tupac-agent for Linux microVMs (initramfs) and macOS guests (LaunchDaemon)
agents:
	GOOS=linux  GOARCH=arm64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/tupac-agent-linux-arm64 ./cmd/tupac-agent
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/tupac-agent-darwin-arm64 ./cmd/tupac-agent

## vmm: Swift VM host process (macOS only)
vmm:
	cd swift && swift build -c release --product tupac-vmm
	cp swift/.build/release/tupac-vmm $(BIN)/tupac-vmm

## bar: TupacBar.app menu bar app (macOS only)
bar:
	scripts/build-tupacbar.sh $(BIN)

## sign: ad-hoc sign tupac-vmm with the virtualization entitlement (required by VZ)
sign:
	codesign --sign - --force --entitlements swift/Entitlements/tupac-vmm.entitlements $(BIN)/tupac-vmm
	codesign -d --entitlements - $(BIN)/tupac-vmm | grep -q com.apple.security.virtualization

## install: copy binaries to $(PREFIX)/bin and agents to $(PREFIX)/libexec/tupac
install: build
	install -d $(PREFIX)/bin $(PREFIX)/libexec/tupac
	install -m 0755 $(BIN)/tupac $(BIN)/tupac-vmm $(PREFIX)/bin/
	install -m 0755 $(BIN)/tupac-agent-linux-arm64 $(BIN)/tupac-agent-darwin-arm64 $(PREFIX)/libexec/tupac/

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

## test-qemu: boot the real guest stack in QEMU (needs TUPAC_KERNEL and qemu-system-aarch64)
test-qemu:
	$(GO) test -tags qemu -v -count=1 ./test/qemuboot/

## kernel: build the microVM kernel (LINUX_SRC=path/to/linux)
kernel:
	guest/kernel/build.sh $(LINUX_SRC) dist/guest

proto:
	buf lint
	buf generate

lint:
	gofmt -l . | (! grep .)
	$(GO) vet ./...
	GOOS=darwin GOARCH=arm64 $(GO) vet ./...

clean:
	rm -rf $(BIN) dist swift/.build
