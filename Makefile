GO        ?= go
MODULE    := github.com/KeithCoreDumped/agentbox
VERSION   ?= $(shell git describe --always --dirty)
LDFLAGS   := -X $(MODULE)/internal/cli.version=$(VERSION)
BIN       := bin
IMAGE     ?= ghcr.io/keithcoredumped/agentbox-base:dev
# Debian apt mirror host for `make image`, e.g. mirrors.ustc.edu.cn;
# empty keeps deb.debian.org. Baked into the image's apt sources.
DEBIAN_MIRROR ?=
# Component versions for `make image`; empty resolves the latest
# upstream release via image/resolve-versions.sh, same as CI.
CLAUDE_CODE_VERSION  ?=
CODEX_VERSION        ?=
GROK_VERSION         ?=
CCSTATUSLINE_VERSION ?=
GH_VERSION           ?=
UV_VERSION           ?=
export CLAUDE_CODE_VERSION CODEX_VERSION GROK_VERSION CCSTATUSLINE_VERSION GH_VERSION UV_VERSION

# agentbox-exec runs inside the Linux image; build it static for the
# container arch (OrbStack on Apple Silicon -> arm64).
EXEC_GOOS   := linux
EXEC_GOARCH ?= arm64

SHIM_DIR := $(HOME)/.local/lib/agentbox/bin
BIN_DIR  := $(HOME)/.local/bin

.PHONY: all build build-exec image install uninstall test vet clean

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
	versions=$$(image/resolve-versions.sh) && \
	docker build --platform linux/$(EXEC_GOARCH) \
		--build-arg DEBIAN_MIRROR=$(DEBIAN_MIRROR) \
		--build-arg AGENTBOX_HELPER_PROTOCOL=$(HELPER_PROTOCOL) \
		--build-arg AGENTBOX_COMMIT=$(SOURCE_COMMIT) \
		--build-arg AGENTBOX_EPOCH=$(EPOCH) \
		$$(printf -- '--build-arg %s ' $$versions) \
		-t $(IMAGE) -f image/Dockerfile .

# Install layout per design 01 §1: main binary in ~/.local/bin, claude/codex/grok
# symlinks confined to the private shim dir (recursion-guard prerequisite).
install: build
	install -d $(BIN_DIR) $(SHIM_DIR)
	install -m 0755 $(BIN)/agentbox $(BIN_DIR)/agentbox
	ln -sf $(BIN_DIR)/agentbox $(SHIM_DIR)/claude
	ln -sf $(BIN_DIR)/agentbox $(SHIM_DIR)/codex
	ln -sf $(BIN_DIR)/agentbox $(SHIM_DIR)/grok
	$(BIN_DIR)/agentbox config init
	@echo "Add $(SHIM_DIR) early in your login-shell PATH."

uninstall:
	rm -f $(SHIM_DIR)/claude $(SHIM_DIR)/codex $(SHIM_DIR)/grok $(BIN_DIR)/agentbox

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

clean:
	rm -rf $(BIN)
