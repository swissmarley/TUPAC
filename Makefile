# TUPAC build orchestration. Most targets work on Linux (CI); `vmm`, `sign` and `install`
# need macOS with Xcode command line tools.

GO        ?= go
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT    ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS   := -s -w -X github.com/swissmarley/tupac/internal/version.Version=$(VERSION) -X github.com/swissmarley/tupac/internal/version.Commit=$(COMMIT)
BIN       := bin
PREFIX    ?= /usr/local

.PHONY: all build cli agents vmm bar package sign install test test-race test-qemu proto lint clean kernel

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
	VERSION=$(VERSION) scripts/build-tupacbar.sh $(BIN)

## package: release archives in dist/ from a finished build (KERNEL=dir with the guest Image)
package:
	scripts/package-release.sh $(VERSION) $(KERNEL) dist

## sign: ad-hoc sign tupac-vmm with the virtualization entitlement (required by VZ)
sign:
	codesign --sign - --force --entitlements swift/Entitlements/tupac-vmm.entitlements $(BIN)/tupac-vmm
	codesign -d --entitlements - $(BIN)/tupac-vmm | grep -q com.apple.security.virtualization

## install: copy the built binaries to $(PREFIX)/bin and the agents to $(PREFIX)/libexec/tupac.
## Build first as your own user (`make build && sudo make install`), so that sudo never builds.
INSTALL_BINS   := tupac tupacd tupac-vmm
INSTALL_AGENTS := tupac-agent-linux-arm64 tupac-agent-darwin-arm64
install:
	@for f in $(INSTALL_BINS) $(INSTALL_AGENTS); do \
		test -x $(BIN)/$$f || { echo "$(BIN)/$$f is missing: run 'make build' first (without sudo)"; exit 1; }; \
	done
	install -d $(PREFIX)/bin $(PREFIX)/libexec/tupac
	install -m 0755 $(addprefix $(BIN)/,$(INSTALL_BINS)) $(PREFIX)/bin/
	install -m 0755 $(addprefix $(BIN)/,$(INSTALL_AGENTS)) $(PREFIX)/libexec/tupac/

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
	$(GO) vet -tags qemu ./test/qemuboot/

clean:
	rm -rf $(BIN) dist swift/.build
