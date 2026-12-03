# Managed runtime image. Host-side tool layers provide Claude, Codex, Grok,
# ccstatusline, uv/uvx and gh. Updating a host CLI does not rebuild this image.
FROM node:22-trixie-slim

# sudo is the in-container root path for installing extra toolchain libs
# (docs/design/container-user.md §4); NOPASSWD is unconditional and has no off switch.
# DEBIAN_MIRROR (host only, e.g. mirrors.ustc.edu.cn) replaces
# deb.debian.org for the build and stays in the image, so in-container
# `sudo apt-get install` uses it too. Empty keeps the Debian default (CI).
# uid/gid 1000 must stay free: the host user is created per container
# by agentbox-exec --ensure-user at create time (docs/design/container-user.md §3).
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
    ln -s /usr/bin/fdfind /usr/local/bin/fd; \
    rm -rf /var/lib/apt/lists/*; \
    printf 'ALL ALL=(ALL:ALL) NOPASSWD: ALL\n' > /etc/sudoers.d/agentbox; \
    chmod 0440 /etc/sudoers.d/agentbox; \
    userdel --remove node; \
    (groupdel node 2>/dev/null || true)

ENV LANG=C.UTF-8
ENV PATH="/run/agentbox/ro/tools/bin:${PATH}"

# Configuration contents are regenerated in the existing RunDir before sessions.
# Missing targets (including on macOS) are treated as absent system configs.
RUN install -d -m 0755 /etc/uv \
    && ln -s /run/agentbox/ro/config/uv.toml /etc/uv/uv.toml \
    && ln -s /run/agentbox/ro/config/pip.conf /etc/pip.conf

# /etc/profile resets PATH for login shells; profile.d restores the tool layer.
# Only containers created from this image get them; existing ones are not migrated.
COPY image/rootfs/ /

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
ARG AGENTBOX_EPOCH=2
ARG AGENTBOX_REVISION=
LABEL io.agentbox.compat-epoch=${AGENTBOX_EPOCH}
LABEL io.agentbox.revision=${AGENTBOX_REVISION}

COPY environment/epoch /usr/share/agentbox/epoch
COPY environment/migrations /usr/share/agentbox/migrations

# Baseline manifest for cross-epoch replay (docs/design/upgrade-and-migration.md §8):
# dpkg packages, apt manual marks, global npm/system pip packages and the
# hash of every file under /etc, /usr/local and /opt, as the collector sees
# them. Keep this the last filesystem step so the manifest covers the image.
RUN --mount=type=bind,source=internal/replay/collect.sh,target=/tmp/agentbox-collect.sh \
    sh /tmp/agentbox-collect.sh > /tmp/agentbox-baseline.json \
    && mv /tmp/agentbox-baseline.json /usr/share/agentbox/baseline.json \
    && chmod 0644 /usr/share/agentbox/baseline.json
