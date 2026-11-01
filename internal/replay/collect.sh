#!/bin/sh
# Agentbox system-state collector, format 1.
#
# Runs as root inside a Debian-based agentbox container (or an image build
# step) and prints one JSON document describing the system-level state that
# cross-epoch replay compares: dpkg packages and versions, apt manual marks,
# dpkg conffile checksums, global npm packages, system pip packages, every
# entry under /etc, /usr/local and /opt with its content hash, and the files
# under the rest of /usr that no dpkg package owns.
#
# The base image stores this output as /usr/share/agentbox/baseline.json; the
# host CLI pipes the same script into `sh -s` in old containers and in
# temporary containers of old base images. Only POSIX sh, coreutils,
# findutils, sed, awk and dpkg are required.
#
# String encoding: printable ASCII is written as-is; every other byte b is
# written as the JSON escape \u00XX, so the document is valid JSON for any
# file name and readers map each code point < 256 back to one byte.
# Mount points (bind mounts, grants, Docker's /etc/hosts) and __pycache__
# directories are skipped.
set -u
LC_ALL=C
export LC_ALL
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH
umask 077
t=$(mktemp -d 2>/dev/null) || t=/tmp/agentbox-collect.$$
mkdir -p "$t" || exit 1
trap 'rm -rf "$t"' EXIT INT TERM

esc_awk='
BEGIN { for (i = 1; i < 256; i++) ord[sprintf("%c", i)] = i }
function esc(s,    out, i, c, n) {
	if (s ~ /^[ -~]*$/ && index(s, "\"") == 0 && index(s, "\\") == 0) return s
	out = ""
	n = length(s)
	for (i = 1; i <= n; i++) {
		c = substr(s, i, 1)
		if (c == "\"") out = out "\\\""
		else if (c == "\\") out = out "\\\\"
		else if (c ~ /^[ -~]$/) out = out c
		else out = out sprintf("\\u%04x", ord[c])
	}
	return out
}'

# jstr: stdin as one JSON string (lines joined with \n).
jstr() {
	awk "$esc_awk"'
	{ out = out (NR > 1 ? "\\n" : "") esc($0) }
	END { printf "\"%s\"", out }'
}

# jval: argument as one JSON string.
jval() {
	printf '%s\n' "$1" | jstr
}

# Mount points inside the scanned roots are pruned.
cut -d' ' -f5 /proc/self/mountinfo 2>/dev/null |
	sed 's/\\040/ /g; s/\\011/	/g; s/\\012/?/g; s/\\134/\\/g' > "$t/mounts"
# Python bytecode caches are regenerated and never compared.
set -- -name __pycache__ -prune -o
while IFS= read -r mp; do
	case "$mp" in
	/etc | /etc/* | /usr | /usr/* | /opt | /opt/*) set -- "$@" -path "$mp" -prune -o ;;
	esac
done < "$t/mounts"

roots=
for r in /etc /usr/local /opt; do
	[ -d "$r" ] && roots="$roots $r"
done

fmt='%y\t%m\t%U\t%G\t%s\t%l\t%p\0'
# shellcheck disable=SC2086
find $roots -xdev "$@" -printf "$fmt" 2>/dev/null | tr '\n\0' '?\n' > "$t/meta"
# shellcheck disable=SC2086
find $roots -xdev "$@" -type f -print0 2>/dev/null | xargs -0 -r sha256sum 2>/dev/null > "$t/sha"
if [ -d /etc ]; then
	find /etc -xdev "$@" -type f -print0 2>/dev/null | xargs -0 -r md5sum 2>/dev/null > "$t/md5"
else
	: > "$t/md5"
fi

# Paths owned by dpkg packages (with merged-/usr aliases and diversions).
cat /var/lib/dpkg/info/*.list 2>/dev/null > "$t/owned.raw"
{
	cat "$t/owned.raw"
	sed -n 's#^/\(bin\|sbin\|lib\|lib32\|lib64\|libx32\)/#/usr/\1/#p' "$t/owned.raw"
	dpkg-divert --list 2>/dev/null | sed -n 's/^.* to \(.*\) by .*$/\1/p; s/^local diversion of .* to \(.*\)$/\1/p'
} > "$t/owned"

find /usr -xdev -path /usr/local -prune -o "$@" ! -type d -printf "$fmt" 2>/dev/null |
	tr '\n\0' '?\n' > "$t/usrall"
awk -F'\t' 'FILENAME == ARGV[1] { owned[$0] = 1; next }
{
	p = $7
	for (i = 8; i <= NF; i++) p = p "\t" $i
	if (!(p in owned)) print
}' "$t/owned" "$t/usrall" > "$t/usrmeta"
awk -F'\t' '$1 == "f" { p = $7; for (i = 8; i <= NF; i++) p = p "\t" $i; printf "%s%c", p, 0 }' "$t/usrmeta" |
	xargs -0 -r sha256sum 2>/dev/null >> "$t/sha"
cat "$t/usrmeta" >> "$t/meta"

arch=$(dpkg --print-architecture 2>/dev/null)
epoch=$(cat /usr/share/agentbox/epoch 2>/dev/null)
os_id=
os_version=
os_codename=
if [ -r /etc/os-release ]; then
	os_id=$(. /etc/os-release && printf '%s' "${ID:-}")
	os_version=$(. /etc/os-release && printf '%s' "${VERSION_ID:-}")
	os_codename=$(. /etc/os-release && printf '%s' "${VERSION_CODENAME:-}")
fi
lists=false
if ls /var/lib/apt/lists/*_Packages* > /dev/null 2>&1; then
	lists=true
fi

printf '{"format":1,"arch":%s,"epoch":%s,"os":{"id":%s,"version":%s,"codename":%s},"aptLists":%s' \
	"$(jval "$arch")" "$(jval "$epoch")" "$(jval "$os_id")" "$(jval "$os_version")" "$(jval "$os_codename")" "$lists"

printf ',"packages":['
dpkg-query -W -f='${db:Status-Abbrev}\t${binary:Package}\t${Version}\n' 2>/dev/null |
	awk -F'\t' "$esc_awk"'
	{ printf "%s[\"%s\",\"%s\",\"%s\"]", (n++ ? "," : ""), esc($1), esc($2), esc($3) }'
printf '],"manual":['
apt-mark showmanual 2>/dev/null | awk "$esc_awk"'
	NF { printf "%s\"%s\"", (n++ ? "," : ""), esc($0) }'
printf '],"conffiles":['
dpkg-query -W -f='${Conffiles}\n' 2>/dev/null | awk "$esc_awk"'
	$1 ~ /^\// && NF >= 2 { printf "%s[\"%s\",\"%s\"]", (n++ ? "," : ""), esc($1), esc($2) }'
printf '],"mounts":['
awk "$esc_awk"'NF { printf "%s\"%s\"", (n++ ? "," : ""), esc($0) }' "$t/mounts"

printf '],"files":['
awk -F'\t' "$esc_awk"'
function unq(s) { gsub(/\\n/, "?", s); gsub(/\\\\/, "\\", s); return s }
FILENAME == ARGV[1] || FILENAME == ARGV[2] {
	line = $0
	quoted = substr(line, 1, 1) == "\\"
	if (quoted) line = substr(line, 2)
	sp = index(line, " ")
	h = substr(line, 1, sp - 1)
	p = substr(line, sp + 2)
	if (quoted) p = unq(p)
	if (FILENAME == ARGV[1]) sha[p] = h; else md5h[p] = h
	next
}
FILENAME == ARGV[3] { owned[$0] = 1; next }
{
	p = $7
	for (i = 8; i <= NF; i++) p = p "\t" $i
	if (p == "") next
	r = "{\"p\":\"" esc(p) "\",\"t\":\"" esc($1) "\",\"m\":\"" esc($2) "\",\"u\":" ($3 + 0) ",\"g\":" ($4 + 0) ",\"s\":" ($5 + 0)
	if (p in sha) r = r ",\"h\":\"" sha[p] "\""
	if (p in md5h) r = r ",\"md5\":\"" md5h[p] "\""
	if ($1 == "l") r = r ",\"l\":\"" esc($6) "\""
	if (p in owned) r = r ",\"o\":true"
	printf "%s%s}", (n++ ? "," : ""), r
}' "$t/sha" "$t/md5" "$t/owned" "$t/meta"
printf ']'

printf ',"npm":['
n=0
for d in /usr/local/lib/node_modules/* /usr/local/lib/node_modules/@*/*; do
	[ -e "$d" ] || [ -L "$d" ] || continue
	case "$d" in */@*) [ "${d%/*}" = /usr/local/lib/node_modules ] && continue ;; esac
	[ -f "$d/package.json" ] || [ -L "$d" ] || continue
	[ "$n" -gt 0 ] && printf ','
	n=$((n + 1))
	link=
	[ -L "$d" ] && link=$(readlink "$d")
	printf '{"dir":%s,"link":%s,"packageJson":' "$(jval "$d")" "$(jval "$link")"
	if [ -f "$d/package.json" ]; then jstr < "$d/package.json"; else printf '""'; fi
	printf '}'
done
printf '],"pip":['
n=0
for site in /usr/local/lib/python3*/dist-packages /usr/local/lib/python3*/site-packages; do
	[ -d "$site" ] || continue
	for d in "$site"/*.dist-info "$site"/*.egg-info; do
		[ -e "$d" ] || continue
		meta=
		record=
		if [ -d "$d" ]; then
			if [ -f "$d/METADATA" ]; then meta=$d/METADATA; elif [ -f "$d/PKG-INFO" ]; then meta=$d/PKG-INFO; fi
			if [ -f "$d/RECORD" ]; then record=$d/RECORD; elif [ -f "$d/installed-files.txt" ]; then record=$d/installed-files.txt; fi
		else
			meta=$d
		fi
		[ -n "$meta" ] || continue
		[ "$n" -gt 0 ] && printf ','
		n=$((n + 1))
		printf '{"site":%s,"dist":%s,"metadata":' "$(jval "$site")" "$(jval "${d##*/}")"
		sed '/^$/q' "$meta" | jstr
		printf ',"record":'
		if [ -n "$record" ]; then jstr < "$record"; else printf '""'; fi
		printf '}'
	done
done
printf ']}\n'
