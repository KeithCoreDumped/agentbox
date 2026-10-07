# Managed image shared by all workspaces (design 02 §5).
# Contains Claude Code, Codex CLI, the Grok native CLI, the agentbox-exec
# wrapper, tini, sudo, and common agent tools (network, search, archive,
# Python+uv, build-essential, gh). No bubblewrap; nested sandbox is
# unsupported. CLI versions freeze with the image digest; updates ship
# only via `agentbox image update`.
#
# Versions: every component follows its latest upstream release.
# image/resolve-versions.sh resolves them once per build (CI and
# `make image`) and passes them as *_VERSION build-args so all arches
# match and changed versions invalidate their layer. The `latest`
# defaults only apply to a bare `docker build`.
#
# Layering (plan 260927-image-build-and-pull): each CLI is installed in
# its own builder stage under /out and merged with COPY --link, so a
# change to one component yields exactly one new layer digest and the
# others are reused. Final layers are ordered by change frequency.
#
# COPY --from does not expand ARG, so uv is introduced as a named stage.
ARG UV_VERSION=latest
FROM ghcr.io/astral-sh/uv:${UV_VERSION} AS uv

# Shared builder for npm installs and unpacking; never in the final image.
FROM node:22-trixie-slim AS npm-base

# statusLine tool (design 02 §5, §8.4). The per-stage
# .package-lock.json is dropped so the merged COPY layers do not
# overwrite each other.
FROM npm-base AS ccstatusline
ARG CCSTATUSLINE_VERSION=latest
RUN npm install -g --prefix /out/usr/local ccstatusline@${CCSTATUSLINE_VERSION} \
    && rm -f /out/usr/local/lib/node_modules/.package-lock.json

# Native Grok CLI (not the npm wrapper). The wrapper would unpack into
# the build user's ~/.grok/bin, which is not the runtime HOME (host HOME)
# (design 02 §5, §8.5). The grok-linux-* `latest` dist-tag lags behind,
# so `latest` is resolved through the main package.
FROM npm-base AS grok
ARG GROK_VERSION=latest
ARG TARGETARCH
WORKDIR /tmp/grok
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
    ver="${GROK_VERSION}"; \
    if [ "$ver" = latest ]; then ver="$(npm view @xai-official/grok version)"; fi; \
    install -d /out/usr/local/bin; \
    npm pack "@xai-official/${pkg}@${ver}"; \
    tar -xzf "xai-official-${pkg}-${ver}.tgz"; \
    if [ -f package/bin/grok.br ]; then \
      node -e "const fs=require('fs');const z=require('zlib');fs.writeFileSync('/out/usr/local/bin/grok', z.brotliDecompressSync(fs.readFileSync('package/bin/grok.br')));"; \
    elif [ -f package/bin/grok ]; then \
      cp package/bin/grok /out/usr/local/bin/grok; \
    else \
      echo "grok binary missing from ${pkg}" >&2; exit 1; \
    fi; \
    chmod 0755 /out/usr/local/bin/grok

# Real CLIs; the image must never contain agentbox shims (design 01 §4).
# npm silently skips a platform-native optional dependency whose
# download fails, leaving a CLI that cannot start; `--version` fails the
# stage instead.
FROM npm-base AS codex
ARG CODEX_VERSION=latest
RUN npm install -g --prefix /out/usr/local @openai/codex@${CODEX_VERSION} \
    && rm -f /out/usr/local/lib/node_modules/.package-lock.json \
    && /out/usr/local/bin/codex --version

FROM npm-base AS claude-code
ARG CLAUDE_CODE_VERSION=latest
RUN npm install -g --prefix /out/usr/local @anthropic-ai/claude-code@${CLAUDE_CODE_VERSION} \
    && rm -f /out/usr/local/lib/node_modules/.package-lock.json \
    && /out/usr/local/bin/claude --version

FROM node:22-trixie-slim

# sudo is the in-container root path for installing extra toolchain libs
# (design 02 §6); NOPASSWD is unconditional and has no off switch.
# DEBIAN_MIRROR (host only, e.g. mirrors.ustc.edu.cn) replaces
# deb.debian.org for the build and stays in the image, so in-container
# `sudo apt-get install` uses it too. Empty keeps the Debian default (CI).
# uid/gid 1000 must stay free: the host user is created per container
# by agentbox-exec --ensure-user at create time (design 02 §6).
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
    ln -s /usr/bin/fdfind /usr/local/bin/fd; \
    rm -rf /var/lib/apt/lists/*; \
    printf 'ALL ALL=(ALL:ALL) NOPASSWD: ALL\n' > /etc/sudoers.d/agentbox; \
    chmod 0440 /etc/sudoers.d/agentbox; \
    userdel --remove node; \
    (groupdel node 2>/dev/null || true)

# gh from GitHub's apt repo, which serves only the newest release. Its
# own layer, declared after the base RUN, so a gh release does not
# rebuild the apt toolchain above.
ARG GH_VERSION=latest
RUN set -eux; \
    pkg=gh; \
    if [ "${GH_VERSION}" != latest ]; then pkg="gh=${GH_VERSION}"; fi; \
    apt-get update; \
    apt-get install -y --no-install-recommends "$pkg"; \
    rm -rf /var/lib/apt/lists/*

ENV LANG=C.UTF-8

COPY --link --from=uv /uv /uvx /usr/local/bin/
COPY --link --from=ccstatusline /out/ /
COPY --link --from=grok /out/ /
COPY --link --from=codex /out/ /
COPY --link --from=claude-code /out/ /

# buildx injects TARGETARCH per platform; builds pick the matching
# cross-compiled binary. Without it (plain docker build) the unsuffixed
# name is used.
ARG TARGETARCH
COPY --link bin/agentbox-exec${TARGETARCH:+-}${TARGETARCH} /usr/local/bin/agentbox-exec

# Environment version: revision is assigned only by the GHCR publish
# flow. Local `make image` leaves it empty (unversioned).
ARG AGENTBOX_HELPER_PROTOCOL
ARG AGENTBOX_COMMIT
LABEL io.agentbox.helper-protocol=${AGENTBOX_HELPER_PROTOCOL}
LABEL org.opencontainers.image.revision=${AGENTBOX_COMMIT}
ARG AGENTBOX_EPOCH=1
ARG AGENTBOX_REVISION=
ARG CLAUDE_CODE_VERSION=latest
ARG CODEX_VERSION=latest
ARG GROK_VERSION=latest
ARG CCSTATUSLINE_VERSION=latest
ARG UV_VERSION=latest
LABEL io.agentbox.compat-epoch=${AGENTBOX_EPOCH}
LABEL io.agentbox.revision=${AGENTBOX_REVISION}
LABEL io.agentbox.claude-code.version=${CLAUDE_CODE_VERSION}
LABEL io.agentbox.codex.version=${CODEX_VERSION}
LABEL io.agentbox.grok.version=${GROK_VERSION}
LABEL io.agentbox.ccstatusline.version=${CCSTATUSLINE_VERSION}
LABEL io.agentbox.gh.version=${GH_VERSION}
LABEL io.agentbox.uv.version=${UV_VERSION}

COPY environment/epoch /usr/share/agentbox/epoch
COPY environment/migrations /usr/share/agentbox/migrations
