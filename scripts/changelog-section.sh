#!/usr/bin/env bash
# Prints the body of the "## <tag>" section of a CHANGELOG (default
# docs/user/CHANGELOG.md), without the heading and surrounding blank lines.
# Fails if the section is missing or empty. release.yml uses it for notes.
# Usage: scripts/changelog-section.sh <tag> [changelog]
set -euo pipefail

if [ $# -lt 1 ] || [ $# -gt 2 ] || [ -z "$1" ]; then
  echo "usage: $0 <tag> [changelog]" >&2
  exit 2
fi
tag="$1"
file="${2:-docs/user/CHANGELOG.md}"
if [ ! -f "$file" ]; then
  echo "changelog-section: $file not found" >&2
  exit 1
fi

body=$(awk -v want="## $tag" '
  /^[ \t]*(```|~~~)/ { f = !f }
  !f && /^## / { if (on) exit; if ($0 == want) { on = 1; found = 1; next } }
  on { print }
  END { if (!found) exit 3 }
' "$file") || {
  echo "changelog-section: $file has no \"## $tag\" section" >&2
  exit 1
}
# Trim leading and trailing blank lines ($(...) already drops trailing ones).
body=$(printf '%s\n' "$body" | awk 'NF { seen = 1 } seen')
if [ -z "$body" ]; then
  echo "changelog-section: \"## $tag\" section in $file is empty" >&2
  exit 1
fi
printf '%s\n' "$body"
