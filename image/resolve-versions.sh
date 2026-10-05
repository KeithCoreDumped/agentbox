#!/bin/sh
# Resolves the managed image's component versions and prints them as
# KEY=VERSION lines (Dockerfile build-arg names). Every component
# follows its latest upstream release; a variable already set in the
# environment is kept as is. CI (image.yml) and `make image` both use
# this, so every arch of one build installs the same versions.
set -eu

npm_latest() {
  npm view "$1" version
}

# The grok-linux-* `latest` dist-tag lags behind; follow the main
# package and require both platform packages at that version.
grok_latest() {
  v=$(npm view @xai-official/grok version)
  for pkg in grok-linux-x64 grok-linux-arm64; do
    if [ "$(npm view "@xai-official/${pkg}@${v}" version)" != "$v" ]; then
      echo "grok: @xai-official/${pkg}@${v} not published" >&2
      exit 1
    fi
  done
  echo "$v"
}

# GitHub's apt repo keeps only the newest gh, so read the version the
# repo actually serves, and require both arches to agree.
gh_latest() {
  v=
  for arch in amd64 arm64; do
    a=$(curl -fsSL "https://cli.github.com/packages/dists/stable/main/binary-${arch}/Packages" |
      awk '/^Package: /{p=($2=="gh")} p&&/^Version: /{print $2}' | sort -V | tail -1)
    if [ -z "$a" ]; then
      echo "gh: no ${arch} package in apt repo" >&2
      exit 1
    fi
    if [ -n "$v" ] && [ "$v" != "$a" ]; then
      echo "gh: amd64 ${v} != arm64 ${a}" >&2
      exit 1
    fi
    v=$a
  done
  echo "$v"
}

# ghcr.io/astral-sh/uv is tagged with the bare release version, the
# same one published to PyPI.
uv_latest() {
  curl -fsSL https://pypi.org/pypi/uv/json | jq -r .info.version
}

[ -n "${CLAUDE_CODE_VERSION:-}" ] || CLAUDE_CODE_VERSION=$(npm_latest @anthropic-ai/claude-code)
[ -n "${CODEX_VERSION:-}" ] || CODEX_VERSION=$(npm_latest @openai/codex)
[ -n "${GROK_VERSION:-}" ] || GROK_VERSION=$(grok_latest)
[ -n "${CCSTATUSLINE_VERSION:-}" ] || CCSTATUSLINE_VERSION=$(npm_latest ccstatusline)
[ -n "${GH_VERSION:-}" ] || GH_VERSION=$(gh_latest)
[ -n "${UV_VERSION:-}" ] || UV_VERSION=$(uv_latest)

for k in CLAUDE_CODE_VERSION CODEX_VERSION GROK_VERSION CCSTATUSLINE_VERSION GH_VERSION UV_VERSION; do
  eval "v=\${$k}"
  case "$v" in
    ''|*[!0-9A-Za-z.+~-]*) echo "${k}: unresolved or malformed version '${v}'" >&2; exit 1 ;;
  esac
  echo "${k}=${v}"
done
