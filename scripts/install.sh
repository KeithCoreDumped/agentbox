#!/bin/sh
# Install or update the agentbox CLI from KeithCoreDumped/agentbox.
#
#   curl -fsSL https://github.com/KeithCoreDumped/agentbox/releases/latest/download/install.sh | sh
#   curl -fsSL -x http://127.0.0.1:7890 .../install.sh | sh -s -- --proxy http://127.0.0.1:7890
#
# Options (environment variable in parentheses):
#   --version vX.Y.Z   release tag; default latest           (AGENTBOX_VERSION)
#   --proxy URL        proxy for downloads, passed to curl -x (AGENTBOX_PROXY)
#                      without it curl honors https_proxy / all_proxy / no_proxy
#   --bin-dir DIR      install directory; default ~/.local/bin (AGENTBOX_BIN_DIR)
#   --archive FILE     install a downloaded agentbox_<os>_<arch>.tar.gz offline;
#                      SHA256SUMS from the same release must sit next to it
set -eu

REPO="KeithCoreDumped/agentbox"
version="${AGENTBOX_VERSION:-}"
proxy="${AGENTBOX_PROXY:-}"
bin_dir="${AGENTBOX_BIN_DIR:-$HOME/.local/bin}"
archive=""

die() { echo "install.sh: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
	case "$1" in
	--version) [ $# -ge 2 ] || die "--version needs a value"; version="$2"; shift 2 ;;
	--proxy) [ $# -ge 2 ] || die "--proxy needs a value"; proxy="$2"; shift 2 ;;
	--bin-dir) [ $# -ge 2 ] || die "--bin-dir needs a value"; bin_dir="$2"; shift 2 ;;
	--archive) [ $# -ge 2 ] || die "--archive needs a value"; archive="$2"; shift 2 ;;
	-h | --help) echo "usage: install.sh [--version vX.Y.Z] [--proxy URL] [--bin-dir DIR] [--archive FILE]"; exit 0 ;;
	*) die "unknown option $1" ;;
	esac
done

case "$(uname -s)" in
Linux) os=linux ;;
Darwin) os=darwin ;;
*) die "unsupported OS $(uname -s)" ;;
esac
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture $(uname -m)" ;;
esac
asset="agentbox_${os}_${arch}.tar.gz"

if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum "$1" | cut -d' ' -f1; }
elif command -v shasum >/dev/null 2>&1; then
	sha256() { shasum -a 256 "$1" | cut -d' ' -f1; }
else
	die "need sha256sum or shasum"
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' INT TERM

if [ -n "$archive" ]; then
	[ -f "$archive" ] || die "$archive not found"
	sums="$(dirname "$archive")/SHA256SUMS"
	[ -f "$sums" ] || die "$sums not found; copy it from the same release"
	cp "$archive" "$tmp/$asset"
	cp "$sums" "$tmp/SHA256SUMS"
else
	command -v curl >/dev/null 2>&1 || die "need curl"
	if [ -n "$version" ]; then
		base="https://github.com/$REPO/releases/download/$version"
	else
		base="https://github.com/$REPO/releases/latest/download"
	fi
	fetch() {
		url="$1" out="$2"
		set -- -fsSL --connect-timeout 15 --retry 3
		# Also retry dropped transfers (curl 56), which plain --retry skips.
		if curl --retry-all-errors --version >/dev/null 2>&1; then
			set -- "$@" --retry-all-errors
		fi
		[ -z "$proxy" ] || set -- "$@" -x "$proxy"
		curl "$@" -o "$out" "$url"
	}
	echo "Downloading $asset from $base"
	fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" || die "download SHA256SUMS failed (set --proxy or https_proxy?)"
	fetch "$base/$asset" "$tmp/$asset" || die "download $asset failed (set --proxy or https_proxy?)"
fi

want="$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1 }' "$tmp/SHA256SUMS")"
[ -n "$want" ] || die "$asset not listed in SHA256SUMS"
[ "$(sha256 "$tmp/$asset")" = "$want" ] || die "checksum mismatch for $asset"

tar -xzf "$tmp/$asset" -C "$tmp" agentbox
mkdir -p "$bin_dir"
# Rename into place so a running agentbox keeps its old inode.
cp "$tmp/agentbox" "$bin_dir/.agentbox.new"
chmod 0755 "$bin_dir/.agentbox.new"
mv -f "$bin_dir/.agentbox.new" "$bin_dir/agentbox"

"$bin_dir/agentbox" version
# A running link agent or container reaper still serves the old binary's code;
# replace idle ones now (re-registering running uv containers). Best-effort:
# never fails the install.
"$bin_dir/agentbox" __refresh-daemons || true
"$bin_dir/agentbox" setup
case ":$PATH:" in
*":$bin_dir:"*) ;;
*) echo "Add $bin_dir to your PATH as well." ;;
esac
