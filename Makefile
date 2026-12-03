.PHONY: build desktop-macos desktop-windows test test-install test-menu

build:
	go build -o bin/bee ./cmd/bee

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

