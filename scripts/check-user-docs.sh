#!/usr/bin/env bash
# Check public Markdown, local link targets, and root CHANGELOG headings.
# Usage: scripts/check-user-docs.sh [--allow-unreleased]
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd -P)
exec python3 - "$root" "$@" <<'PY'
import argparse
from functools import lru_cache
from pathlib import Path
import re
import sys
from urllib.parse import unquote, urlsplit

parser = argparse.ArgumentParser(prog="check-user-docs.sh")
parser.add_argument("root", type=Path, help=argparse.SUPPRESS)
parser.add_argument("--allow-unreleased", action="store_true")
args = parser.parse_args()
root = args.root
design = root / "docs/design"
private_docs = re.compile(r"\bdocs/(?:plans|validation)\b")
date = re.compile(
    r"(?<!\d)(?:\d{4}[-/]\d{1,2}[-/]\d{1,2}|\d{4}年\s*\d{1,2}月(?:\s*\d{1,2}[日号])?"
    r"|20\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])"
    r"|(?:\d{1,2}\s+)?(?:Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|Jun(?:e)?"
    r"|Jul(?:y)?|Aug(?:ust)?|Sep(?:tember)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?)"
    r"\.?\s+(?:\d{1,2},?\s+)?\d{4})(?!\d)",
    re.IGNORECASE,
)
fence = re.compile(r"^\s*(`{3,}|~{3,})(.*)$")
inline_code = re.compile(r"(?<!`)(`+)(?!`).*?(?<!`)\1(?!`)")
destination = r"<([^>]+)>|((?:[^\s()]|\([^()\n]*\))*)"
inline_link = re.compile(r"\]\(\s*(?:" + destination + r")")
reference = re.compile(r"^\s*\[[^]]+\]:\s*(?:" + destination + r")")
heading = re.compile(r"^ {0,3}(#{1,6})[ \t]+(.+?)(?:[ \t]+#+)?[ \t]*$")
version = re.compile(r"v[0-9]+\.[0-9]+\.[0-9]+(?:-(?:alpha|beta|rc)\.[0-9]+)?")
errors = []


def fail(path, number, message):
    location = str(path.relative_to(root))
    if number:
        location += f":{number}"
    errors.append(f"{location}: {message}")


@lru_cache(maxsize=None)
def source(path):
    return path.read_text(encoding="utf-8").splitlines()


def markdown_lines(path):
    delimiter = None
    for number, line in enumerate(source(path), 1):
        match = fence.match(line)
        if delimiter:
            if match and match[1].startswith(delimiter) and not match[2].strip():
                delimiter = None
        elif match:
            delimiter = match[1]
        else:
            yield number, line


@lru_cache(maxsize=None)
def anchors(path):
    names = set()
    for _, line in markdown_lines(path):
        match = heading.match(line)
        if match:
            base = re.sub(r"[^\w -]", "", match[2].strip().lower()).replace(" ", "-")
            name = base
            n = 0
            while name in names:
                n += 1
                name = f"{base}-{n}"
            names.add(name)
        names.update(re.findall(r"""<a\b[^>]*\b(?:id|name)=["']([^"']+)["']""", line))
    return names


def check_link(path, number, target):
    try:
        url = urlsplit(target)
    except ValueError:
        fail(path, number, f"invalid link {target}")
        return
    if url.scheme in {"https", "http", "mailto"}:
        return
    if url.scheme or url.netloc or url.path.startswith("/"):
        fail(path, number, f"expected a relative link: {target}")
        return

    try:
        target_path = (path.parent / unquote(url.path)).resolve() if url.path else path.resolve()
        rel = target_path.relative_to(root)
    except (OSError, RuntimeError, ValueError):
        fail(path, number, f"link leaves the repository or cannot be resolved: {target}")
        return
    if private_docs.match(rel.as_posix()):
        fail(path, number, f"link points to local-only documentation: {target}")
    elif not target_path.exists():
        fail(path, number, f"broken link: {target}")
    elif url.fragment and target_path.suffix.lower() == ".md":
        if unquote(url.fragment) not in anchors(target_path):
            fail(path, number, f"missing heading or anchor: {target}")


root_docs = (*sorted(root.glob("*.md")), root / "LICENSE")
files = [path for path in root_docs if path.name not in {"AGENTS.md", "CLAUDE.md"}]
for folder in (root / "docs/user", design):
    if not folder.is_dir():
        fail(folder, None, "missing documentation directory")
    files.extend(sorted(folder.rglob("*.md")))

for path in files:
    if not path.is_file():
        fail(path, None, "missing document")
        continue
    try:
        path.resolve().relative_to(root)
    except (OSError, RuntimeError, ValueError):
        fail(path, None, "document resolves outside the repository")
        continue
    for number, line in enumerate(source(path), 1):
        if private_docs.search(line):
            fail(path, number, "reference to local-only documentation")
        if path.is_relative_to(design) and date.search(line):
            fail(path, number, "date in a design document")
    if path.suffix.lower() != ".md":
        continue
    for number, line in markdown_lines(path):
        line = inline_code.sub("", line)
        ref = reference.match(line)
        for match in (ref,) if ref else inline_link.finditer(line):
            check_link(path, number, match[1] if match[1] is not None else match[2])

changelog = root / "CHANGELOG.md"
if not changelog.is_file():
    fail(changelog, None, "missing CHANGELOG.md")
else:
    versions = set()
    for number, line in markdown_lines(changelog):
        match = heading.match(line)
        if not match or match[1] != "##":
            continue
        label = match[2]
        valid = version.fullmatch(label)
        if not versions and args.allow_unreleased and label == "未发布":
            valid = True
        if not valid:
            fail(changelog, number, f"invalid version heading: {label}")
        if label in versions:
            fail(changelog, number, f"duplicate heading: {label}")
        versions.add(label)
    if not versions:
        fail(changelog, None, "missing version headings")

for error in errors:
    print(f"check-user-docs: {error}", file=sys.stderr)
if errors:
    raise SystemExit(1)
print("check-user-docs: ok")
PY
