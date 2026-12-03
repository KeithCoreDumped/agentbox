GO        ?= go
MODULE    := github.com/KeithCoreDumped/agentbox
VERSION   ?= $(shell git describe --always --dirty)
# Release builds set DEFAULT_IMAGE to the published eE-rR tag; empty keeps :dev.
DEFAULT_IMAGE ?=
LDFLAGS   := -X $(MODULE)/internal/cli.version=$(VERSION)$(if $(DEFAULT_IMAGE), -X $(MODULE)/internal/config.defaultImage=$(DEFAULT_IMAGE))
BIN       := bin
IMAGE     ?= ghcr.io/keithcoredumped/agentbox-base:dev
# Debian apt mirror host for `make image`, e.g. mirrors.ustc.edu.cn;
# empty keeps deb.debian.org. Baked into the image's apt sources.
DEBIAN_MIRROR ?=
# agentbox-exec runs inside the Linux image; build it static for the
# container arch (OrbStack on Apple Silicon -> arm64).
EXEC_GOOS   := linux
EXEC_GOARCH ?= arm64

SHIM_DIR := $(HOME)/.local/lib/agentbox/bin
BIN_DIR  := $(HOME)/.local/bin

.PHONY: all build build-exec image install uninstall dist test vet clean tools-pin tools-verify

all: build build-exec

build:
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BIN)/agentbox ./cmd/agentbox

build-exec:
	CGO_ENABLED=0 GOOS=$(EXEC_GOOS) GOARCH=$(EXEC_GOARCH) \
		$(GO) build -o $(BIN)/agentbox-exec-$(EXEC_GOARCH) ./cmd/agentbox-exec

HELPER_PROTOCOL = $(shell $(GO) run ./internal/auxfiles/protocol)
SOURCE_COMMIT = $(shell git rev-parse HEAD)

EPOCH ?= $(shell cat environment/epoch 2>/dev/null)

image: build-exec
	docker build --platform linux/$(EXEC_GOARCH) \
		--build-arg DEBIAN_MIRROR=$(DEBIAN_MIRROR) \
		--build-arg AGENTBOX_HELPER_PROTOCOL=$(HELPER_PROTOCOL) \
		--build-arg AGENTBOX_COMMIT=$(SOURCE_COMMIT) \
		--build-arg AGENTBOX_EPOCH=$(EPOCH) \
		-t $(IMAGE) -f image/Dockerfile .

# Install layout per docs/design/shim-and-routing.md §1: main binary in ~/.local/bin; `agentbox setup`
# confines the claude/codex/grok/agy symlinks to the private shim dir
# (recursion-guard prerequisite).
install: build
	install -d $(BIN_DIR)
	install -m 0755 $(BIN)/agentbox $(BIN_DIR)/agentbox
	$(BIN_DIR)/agentbox setup

# Release archives for scripts/install.sh: dist/agentbox_<os>_<arch>.tar.gz
# plus SHA256SUMS, e.g. make dist VERSION=v2.1.0 DEFAULT_IMAGE=...:e2-r1.
DIST_TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
dist:
	rm -rf dist && mkdir -p dist
	set -e; for t in $(DIST_TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; out=dist/agentbox_$${os}_$${arch}; \
		mkdir -p $$out; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath \
			-ldflags "-s -w $(LDFLAGS)" -o $$out/agentbox ./cmd/agentbox; \
		tar -C $$out -czf $$out.tar.gz agentbox; rm -rf $$out; \
	done
	cp scripts/install.sh dist/install.sh
	cd dist && sha256sum agentbox_*.tar.gz install.sh > SHA256SUMS

uninstall:
	rm -f $(SHIM_DIR)/claude $(SHIM_DIR)/codex $(SHIM_DIR)/grok $(SHIM_DIR)/agy $(BIN_DIR)/agentbox

# Pin daily tools: make tools-pin UV=0.9.7 GH=2.83.0 (empty keeps the current pin).
# Downloads each linux/amd64 and linux/arm64 artifact and records url+sha256.
UV ?=
GH ?=
tools-pin:
	$(GO) run ./internal/release/gentools -uv "$(UV)" -gh "$(GH)"

tools-verify:
	$(GO) run ./internal/release/gentools -verify

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

clean:
	rm -rf $(BIN)
