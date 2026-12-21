#!/bin/sh
# Build an isolated acceptance image from a locally available managed base.
# Removes legacy CLI/tool payloads, adds generated-config links and the new helper.
# Old layer bytes remain in the image history; use only for isolated acceptance.
# Usage: image/build-validation.sh BASE_IMAGE NEW_TAG [unversioned|REVISION]
# This is not the published environment/manifest release workflow.
set -eu

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
  echo "usage: $0 BASE_IMAGE NEW_TAG [unversioned|REVISION]" >&2
  exit 2
fi
base_ref=$1
target_ref=$2
validation_revision=${3:-unversioned}
case "$validation_revision" in
  unversioned) validation_revision= ;;
  ''|*[!0-9]*|0) echo 'validation revision must be unversioned or a positive integer' >&2; exit 2 ;;
  *) echo 'versioned validation requires a matching environment manifest bound to the resulting image ID; this script does not create one' >&2 ;;
esac
if [ "$base_ref" = "$target_ref" ]; then
  echo 'use a separate validation tag; do not overwrite the base tag' >&2
  exit 2
fi
if docker image inspect "$target_ref" >/dev/null 2>&1; then
  echo 'validation tag already exists; choose a new tag' >&2
  exit 2
fi

repo_dir=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$repo_dir"
# Resolve a mutable tag once; a private temporary tag will pin this exact ID.
base_id=$(docker image inspect --format '{{.Id}}' "$base_ref")
base_tags=$(docker image inspect --format '{{json .RepoTags}}' "$base_id")
case "$base_tags" in
  '[]'|'null'|'')
    echo 'base must already have a repository tag, so temporary-tag cleanup cannot delete the original image' >&2
    exit 2
    ;;
esac
base_os=$(docker image inspect --format '{{.Os}}' "$base_id")
base_arch=$(docker image inspect --format '{{.Architecture}}' "$base_id")
base_epoch=$(docker image inspect --format '{{index .Config.Labels "io.agentbox.compat-epoch"}}' "$base_id")
repo_epoch=$(cat environment/epoch)
if [ "$base_os" != linux ] || { [ "$base_epoch" != "$repo_epoch" ] && [ "$base_epoch" != 1 ]; }; then
  echo 'base must be a Linux managed image in epoch 1 or the current epoch' >&2
  exit 2
fi
case "$base_arch" in amd64|arm64) ;; *) echo "unsupported base architecture: $base_arch" >&2; exit 2 ;; esac
helper_protocol=$(go run ./internal/auxfiles/protocol)
if [ "$helper_protocol" -lt 5 ]; then
  echo "expected helper protocol 5 or newer, got $helper_protocol; integrate uv interpreter install delegation first" >&2
  exit 2
fi
source_commit=$(git rev-parse HEAD)
source_state=$(git describe --always --dirty)
staging_dir=$(mktemp -d "${TMPDIR:-/tmp}/agentbox-validation.XXXXXX")
base_local_ref="agentbox-validation-base:$(basename "$staging_dir")"
base_tag_created=false
cleanup() {
  if [ "$base_tag_created" = true ]; then
    docker image rm --no-prune "$base_local_ref" >/dev/null ||
      echo "could not remove temporary base tag $base_local_ref" >&2
  fi
  rm -rf "$staging_dir"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' HUP TERM
CGO_ENABLED=0 GOOS=linux GOARCH="$base_arch" go build -o "$staging_dir/agentbox-exec" ./cmd/agentbox-exec
cp environment/epoch "$staging_dir/epoch"
cp -R environment/migrations "$staging_dir/migrations"
cp -R image/rootfs "$staging_dir/rootfs"
cat > "$staging_dir/Dockerfile" <<'DOCKERFILE'
ARG BASE_IMAGE
FROM ${BASE_IMAGE}
# No network: remove every known legacy image installation, preserving runtime.
RUN rm -f /usr/local/bin/claude /usr/local/bin/codex /usr/local/bin/grok \
          /usr/local/bin/ccstatusline /usr/local/bin/uv /usr/local/bin/uvx \
          /usr/bin/gh /usr/local/bin/gh \
    && rm -rf /usr/local/lib/node_modules/@anthropic-ai/claude-code \
              /usr/local/lib/node_modules/@openai/codex \
              /usr/local/lib/node_modules/@openai/codex-linux-* \
              /usr/local/lib/node_modules/ccstatusline \
    && mkdir -p /etc/uv \
    && ln -sfn /run/agentbox/ro/config/uv.toml /etc/uv/uv.toml \
    && ln -sfn /run/agentbox/ro/config/pip.conf /etc/pip.conf
ENV PATH="/run/agentbox/ro/tools/bin:${PATH}"
COPY rootfs/ /
COPY agentbox-exec /usr/local/bin/agentbox-exec
COPY epoch /usr/share/agentbox/epoch
COPY migrations /usr/share/agentbox/migrations
ARG HELPER_PROTOCOL
ARG COMPAT_EPOCH
# Empty explicitly clears the base image's inherited published revision.
ARG VALIDATION_REVISION=
ARG SOURCE_COMMIT
ARG SOURCE_STATE
LABEL io.agentbox.helper-protocol=${HELPER_PROTOCOL} \
      io.agentbox.compat-epoch=${COMPAT_EPOCH} \
      io.agentbox.revision=${VALIDATION_REVISION} \
      org.opencontainers.image.revision=${SOURCE_COMMIT} \
      io.agentbox.claude-code.version="" \
      io.agentbox.codex.version="" \
      io.agentbox.grok.version="" \
      io.agentbox.ccstatusline.version="" \
      io.agentbox.gh.version="" \
      io.agentbox.uv.version="" \
      io.agentbox.validation-only=true \
      io.agentbox.validation.source-state=${SOURCE_STATE}
DOCKERFILE

# BuildKit treats a bare sha256 image ID as a registry name. Give the exact
# local image a fresh name that its Docker driver can resolve without pulling.
if docker image inspect "$base_local_ref" >/dev/null 2>&1; then
  echo "temporary base tag already exists: $base_local_ref" >&2
  exit 2
fi
docker tag "$base_id" "$base_local_ref"
base_tag_created=true
if [ "$(docker image inspect --format '{{.Id}}' "$base_local_ref")" != "$base_id" ]; then
  echo 'temporary base tag did not resolve to the pinned base ID' >&2
  exit 2
fi

docker build --pull=false --network=none --platform "linux/$base_arch" \
  --build-arg "BASE_IMAGE=$base_local_ref" \
  --build-arg "HELPER_PROTOCOL=$helper_protocol" \
  --build-arg "COMPAT_EPOCH=$repo_epoch" \
  --build-arg "VALIDATION_REVISION=$validation_revision" \
  --build-arg "SOURCE_COMMIT=$source_commit" \
  --build-arg "SOURCE_STATE=$source_state" \
  --tag "$target_ref" "$staging_dir"
docker image inspect --format 'validation image: {{.Id}} labels={{json .Config.Labels}}' "$target_ref"
printf 'base image: %s\nsource: %s (%s)\n' "$base_id" "$source_commit" "$source_state"
