# Managed image shared by all workspaces (design 02 §5).
# Contains Claude Code, Codex CLI, the Grok native CLI, the agentbox-exec
# wrapper, tini, sudo, and common agent tools (network, search, archive,
# Python+uv, build-essential, gh). No bubblewrap; nested sandbox is
# unsupported. CLI versions freeze with the image digest; updates ship
# only via `agentbox image update`.
#
# COPY --from does not expand ARG, so uv is introduced as a named stage.
ARG UV_VERSION=0.12.19
FROM ghcr.io/astral-sh/uv:${UV_VERSION} AS uv

FROM node:22-bookworm-slim

# sudo is the in-container root path for installing extra toolchain libs
# (design 02 §6); NOPASSWD is unconditional and has no off switch.
# gh is pinned from GitHub's apt repo; upgrades only via image update.
# DEBIAN_MIRROR (host only, e.g. mirrors.ustc.edu.cn) replaces
# deb.debian.org for the build and stays in the image, so in-container
# `sudo apt-get install` uses it too. Empty keeps the Debian default (CI).
ARG GH_VERSION=2.101.0
ARG DEBIAN_MIRROR=
RUN set -eux; \
    if [ -n "${DEBIAN_MIRROR}" ]; then \
      sed -i "s|deb.debian.org|${DEBIAN_MIRROR}|g" /etc/apt/sources.list.d/debian.sources; \
    fi; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
        ca-certificates git openssh-client tini sudo \
        curl wget jq \
        ripgrep fd-find tree file less \
        procps psmisc lsof strace iproute2 \
        unzip zip xz-utils bzip2 \
        python3 python3-dev python3-pip python3-venv python-is-python3 \
        build-essential pkg-config \
        patch git-lfs gnupg vim nano sqlite3 tzdata; \
    install -d -m 0755 /etc/apt/keyrings; \
    curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
        -o /etc/apt/keyrings/githubcli-archive-keyring.gpg; \
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
        > /etc/apt/sources.list.d/github-cli.list; \
    apt-get update; \
    apt-get install -y --no-install-recommends gh=${GH_VERSION}; \
    ln -s /usr/bin/fdfind /usr/local/bin/fd; \
    rm -rf /var/lib/apt/lists/*; \
    printf 'ALL ALL=(ALL:ALL) NOPASSWD: ALL\n' > /etc/sudoers.d/agentbox; \
    chmod 0440 /etc/sudoers.d/agentbox

COPY --from=uv /uv /uvx /usr/local/bin/

ENV LANG=C.UTF-8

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
