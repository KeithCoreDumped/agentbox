GO        ?= go
MODULE    := github.com/KeithCoreDumped/agentbox
VERSION   ?= $(shell git describe --always --dirty)
LDFLAGS   := -X $(MODULE)/internal/cli.version=$(VERSION)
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

.PHONY: all build build-exec image install uninstall test vet clean tools-pin tools-verify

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
