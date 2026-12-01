#!/usr/bin/env bash
# Checks the public user docs (default docs/user/) before they are synced to
# KeithCoreDumped/agentbox-releases:
#   * every relative markdown link/image target exists and stays inside the
#     docs dir (http/https/mailto and pure #anchors are skipped; absolute
#     paths and other schemes are rejected);
#   * no internal strings (FORBIDDEN below) appear anywhere in the dir;
#   * CHANGELOG.md exists and every "## " heading is vE.R.P or
#     vE.R.P-(alpha|beta|rc).N, without duplicates.
# With --allow-unreleased, the first section may be "## 未发布".
# Usage: scripts/check-user-docs.sh [--allow-unreleased] [dir]
# Runs on bash 3.2 (macOS) and GNU userland (ubuntu-latest).
set -u

# Internal strings that must never reach the public repository.
FORBIDDEN=(
  docs/plans
  docs/validation
  docs/design
  RELEASES_TOKEN
)

allow_unreleased=false
if [ "${1:-}" = "--allow-unreleased" ]; then
  allow_unreleased=true
  shift
fi
dir="${1:-docs/user}"
[ "$dir" = / ] || dir="${dir%/}"
if [ ! -d "$dir" ]; then
  echo "check-user-docs: $dir is not a directory" >&2
  exit 2
fi
root=$(cd "$dir" && pwd -P)
errors=0

fail() {
  echo "check-user-docs: $*" >&2
  errors=$((errors + 1))
}

# Prints "LINE<TAB>TARGET" for every inline link/image target in a markdown
# file, skipping fenced code blocks and inline code spans. Also covers
# reference definitions ("[id]: target").
extract_links() {
  awk '
    /^[ \t]*(```|~~~)/ { fence = !fence; next }
    fence { next }
    {
      line = $0
      gsub(/`[^`]*`/, "", line)
      if (match(line, /^[ \t]*\[[^]]+\]:[ \t]*[^ \t]+/)) {
        t = line
        sub(/^[ \t]*\[[^]]+\]:[ \t]*/, "", t)
        sub(/[ \t].*$/, "", t)
        print NR "\t" t
        next
      }
      while (match(line, /\]\([^)]*\)/)) {
        t = substr(line, RSTART + 2, RLENGTH - 3)
        line = substr(line, RSTART + RLENGTH)
        sub(/^[ \t]+/, "", t)
        if (t ~ /^</) { sub(/^</, "", t); sub(/>.*$/, "", t) }
        else sub(/[ \t].*$/, "", t)
        print NR "\t" t
      }
    }
  ' "$1"
}

# Prints the physical absolute path of an existing file or directory.
physical() {
  if [ -d "$1" ]; then
    (cd "$1" && pwd -P)
  else
    printf '%s/%s\n' "$(cd "$(dirname "$1")" && pwd -P)" "$(basename "$1")"
  fi
}

# 1. Links.
while IFS= read -r -d '' md; do
  rel="${md#"$dir"/}"
  base=$(dirname "$md")
  while IFS="$(printf '\t')" read -r lineno target; do
    case "$target" in
      '' | '#'*) continue ;;
      http://* | https://* | mailto:*) continue ;;
      /*) fail "$rel:$lineno: absolute link $target (use a relative link)"; continue ;;
    esac
    if printf '%s' "$target" | grep -Eq '^[A-Za-z][A-Za-z0-9+.-]*:'; then
      fail "$rel:$lineno: unsupported link scheme in $target"
      continue
    fi
    path="${target%%#*}"
    path="${path%%\?*}"
    [ -n "$path" ] || continue
    if [ ! -e "$base/$path" ]; then
      fail "$rel:$lineno: broken link $target"
      continue
    fi
    abs=$(physical "$base/$path")
    case "$abs/" in
      "$root"/*) ;;
      *) fail "$rel:$lineno: link $target leaves $dir" ;;
    esac
  done < <(extract_links "$md")
done < <(find "$dir" -type f -name '*.md' -print0)

# 2. Forbidden internal strings, in every file including dotfiles.
for s in "${FORBIDDEN[@]}"; do
  while IFS= read -r hit; do
    fail "forbidden string \"$s\" at ${hit#"$dir"/}"
  done < <(grep -rnIF -- "$s" "$dir" | cut -d: -f1-2)
done

# 3. CHANGELOG headings.
changelog="$dir/CHANGELOG.md"
if [ ! -f "$changelog" ]; then
  fail "missing CHANGELOG.md"
else
  while IFS="$(printf '\t')" read -r lineno heading; do
    if [ "$allow_unreleased" = true ] && [ "$heading" = "## 未发布" ]; then
      allow_unreleased=false
      continue
    fi
    allow_unreleased=false
    if ! printf '%s\n' "$heading" | grep -Eq '^## v[0-9]+\.[0-9]+\.[0-9]+(-(alpha|beta|rc)\.[0-9]+)?$'; then
      fail "CHANGELOG.md:$lineno: heading \"$heading\" is not \"## vE.R.P\" or \"## vE.R.P-(alpha|beta|rc).N\""
    fi
  done < <(awk '/^[ \t]*(```|~~~)/ { f = !f; next } !f && /^## / { print NR "\t" $0 }' "$changelog")
  while IFS= read -r dup; do
    fail "CHANGELOG.md: duplicate heading \"$dup\""
  done < <(awk '/^[ \t]*(```|~~~)/ { f = !f; next } !f && /^## / { print }' "$changelog" | sort | uniq -d)
fi

if [ "$errors" -gt 0 ]; then
  echo "check-user-docs: $errors problem(s) in $dir" >&2
  exit 1
fi
echo "check-user-docs: $dir ok"
