# Managed image shared by all workspaces (design 02 §5).
# Contains Claude Code, Codex CLI, the Grok native CLI, the agentbox-exec wrapper, tini, and
# basic dev tools. CLI versions freeze with the image digest; updates ship
# only via `agentbox image update`.
FROM node:22-bookworm-slim

# sudo is the in-container root path for installing toolchain libs
# (design 02 §6); NOPASSWD is unconditional and has no off switch.
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        git \
        openssh-client \
        tini \
        sudo \
    && rm -rf /var/lib/apt/lists/* \
    && printf 'ALL ALL=(ALL:ALL) NOPASSWD: ALL\n' > /etc/sudoers.d/agentbox \
    && chmod 0440 /etc/sudoers.d/agentbox

# Real CLIs plus the statusLine tool; the image must never contain
# agentbox shims (design 01 §4). ccstatusline is version-pinned like the
# CLIs and upgrades only via `agentbox image update` (design 02 §5, §8.4).
ARG CCSTATUSLINE_VERSION=2.2.30
RUN npm install -g @anthropic-ai/claude-code @openai/codex ccstatusline@${CCSTATUSLINE_VERSION} \
    && npm cache clean --force

# Native Grok CLI (not the npm wrapper). The wrapper would unpack into
# the build user's ~/.grok/bin, which is not the runtime HOME=/home/agent.
# Version-pinned; upgrades only via `agentbox image update` (design 02 §5, §8.5).
ARG GROK_VERSION=1.0.41
ARG TARGETARCH
RUN set -eux; \
    arch="${TARGETARCH}"; \
    if [ -z "$arch" ]; then \
      case "$(uname -m)" in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) arch="$(uname -m)" ;; esac; \
    fi; \
    case "$arch" in \
      amd64) pkg=grok-linux-x64 ;; \
      arm64) pkg=grok-linux-arm64 ;; \
      *) echo "unsupported TARGETARCH: $arch" >&2; exit 1 ;; \
    esac; \
    npm pack "@xai-official/${pkg}@${GROK_VERSION}"; \
    tar -xzf "xai-official-${pkg}-${GROK_VERSION}.tgz"; \
    if [ -f package/bin/grok.br ]; then \
      node -e "const fs=require('fs');const z=require('zlib');fs.writeFileSync('/usr/local/bin/grok', z.brotliDecompressSync(fs.readFileSync('package/bin/grok.br')));"; \
    elif [ -f package/bin/grok ]; then \
      cp package/bin/grok /usr/local/bin/grok; \
    else \
      echo "grok binary missing from ${pkg}" >&2; exit 1; \
    fi; \
    chmod 0755 /usr/local/bin/grok; \
    rm -rf package "xai-official-${pkg}-${GROK_VERSION}.tgz"

# /home/agent is the container HOME on a per-profile named volume and must
# be writable by an arbitrary --user uid on Linux hosts (design 02 §6).
RUN mkdir -p /home/agent && chmod 0777 /home/agent

# buildx injects TARGETARCH per platform; builds pick the matching
# cross-compiled binary. Without it (plain docker build) the unsuffixed
# name is used.
ARG TARGETARCH
COPY bin/agentbox-exec${TARGETARCH:+-}${TARGETARCH} /usr/local/bin/agentbox-exec

ENV HOME=/home/agent

# Default to the non-root `node` user (uid/gid 1000 in the node base
# image): Claude Code refuses --dangerously-skip-permissions /
# --allow-dangerously-skip-permissions when euid is 0, which is exactly
# what AionCore spawns. Linux hosts still override this with
# `docker create --user <host-uid>:<host-gid>` (design 02 §6).
USER node
