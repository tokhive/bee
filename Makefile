.PHONY: build build-bridge desktop-macos desktop-windows test test-install test-menu

# A harness sandbox mounts the inference bridge at a fixed Linux path, and the
# sandbox never runs the build host's OS: the bridge is always built for
# Linux. Set BRIDGE_ARCH when the Provider's machine is not amd64.
BRIDGE_ARCH ?= amd64

build: build-bridge
	go build -o bin/bee ./cmd/bee

# build-bridge is the static binary `workspace.inference_bridge` points at. It
# carries a harness sandbox's model traffic to the Bee, so a Bee that offers
# harnesses cannot start without it.
build-bridge:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(BRIDGE_ARCH) go build -trimpath -ldflags='-s -w' -o bin/workspace-bridge-linux-$(BRIDGE_ARCH) ./cmd/workspace-bridge

# Bee.app and its .dmg for macOS. BEE_VERSION=major.minor.patch for a release
# build, ARCH=arm64|x64 to build for the other architecture; see desktop/README.md.
desktop-macos:
	cd desktop && npm ci && sh scripts/package-macos.sh $(ARCH)

# Bee's Windows installer (NSIS), on Windows from Git Bash or cross-compiled
# with cargo-xwin. BEE_VERSION as above, ARCH=x64|arm64; see desktop/README.md.
desktop-windows:
	cd desktop && npm ci && sh scripts/package-windows.sh $(ARCH)

test-install:
	sh -n install.sh
	python3 scripts/test-install.py

test-menu:
	python3 scripts/test-menu.py

test: test-install test-menu
	go vet ./...
	go test -race -timeout=600s ./...
