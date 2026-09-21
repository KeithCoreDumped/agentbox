# Managed image shared by all workspaces (design 02 §5).
# Contains Claude Code, Codex CLI, the agentbox-exec wrapper, tini, and
# basic dev tools. CLI versions freeze with the image digest; updates ship
# only via `agentbox image update`.
FROM node:22-bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        git \
        openssh-client \
        tini \
    && rm -rf /var/lib/apt/lists/*

# Real CLIs only — the image must never contain agentbox shims (design 01 §4).
RUN npm install -g @anthropic-ai/claude-code @openai/codex \
    && npm cache clean --force

# /home/agent is the container HOME on a per-profile named volume and must
# be writable by an arbitrary --user uid on Linux hosts (design 02 §6).
RUN mkdir -p /home/agent && chmod 0777 /home/agent

# buildx injects TARGETARCH per platform; builds pick the matching
# cross-compiled binary. Without it (plain docker build) the unsuffixed
# name is used.
ARG TARGETARCH
COPY bin/agentbox-exec${TARGETARCH:+-}${TARGETARCH} /usr/local/bin/agentbox-exec

ENV HOME=/home/agent
