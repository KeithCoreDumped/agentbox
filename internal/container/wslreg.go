package container

import (
	"bytes"
	"fmt"
	"io"
	"os/exec"
)

// wslRegStubScript installs a stand-in for the Windows reg.exe inside a
// container that runs on a WSL2 kernel.
//
// Claude Code treats any process whose /proc/version names "microsoft" or
// "wsl" as WSL, and a container shares the WSL2 kernel. It then runs the
// fixed path /mnt/c/Windows/System32/reg.exe to read the ClaudeCode policy
// keys of HKLM and HKCU. A container has no /mnt/c, the read fails, and
// Claude keeps CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS off
// (docs/design/agent-config.md §5). A read counts as answered on exit 0 or
// on exit 1 with "unable to find the specified registry key or value" in
// stderr, so the stand-in reports exactly that for the two policy queries:
// the container sees no Windows managed policy. Any other call fails with
// a different message, so it is never mistaken for an answer.
//
// Off a WSL kernel, or when the path already exists, it changes nothing.
// It prints the path it installed. $1 is a root prefix for tests.
const wslRegStubScript = `r=${1:-}
grep -qiE 'microsoft|wsl' "$r/proc/version" 2>/dev/null || exit 0
f=$r/mnt/c/Windows/System32/reg.exe
if [ -e "$f" ] || [ -L "$f" ]; then exit 0; fi
mkdir -p "${f%/*}"
tmp=$(mktemp "${f%/*}/.reg.exe.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT
cat > "$tmp" <<'EOF'
#!/bin/sh
# Agentbox stand-in for Windows reg.exe on a WSL2 kernel. It reads no
# registry: the two Claude Code policy queries report "not found".
case "$#|$1|$2|$3|$4" in
'4|query|HKLM\SOFTWARE\Policies\ClaudeCode|/v|Settings'|'4|query|HKCU\SOFTWARE\Policies\ClaudeCode|/v|Settings')
	echo 'ERROR: The system was unable to find the specified registry key or value.' >&2
	exit 1
	;;
esac
echo 'agentbox: this reg.exe is a stand-in inside the container and reads no Windows registry' >&2
exit 1
EOF
chmod 0755 "$tmp"
mv -f "$tmp" "$f"
trap - EXIT
printf '%s\n' "$f"
`

// installWSLRegStub runs wslRegStubScript after a container generation
// starts. The file lives in the writable layer, so it survives restarts and
// is installed again on the next generation. Without it Claude only keeps
// the critical-path rm prompt, so a failure warns instead of failing.
func installWSLRegStub(c Info, w io.Writer) {
	var stderr bytes.Buffer
	cmd := exec.Command(dockerBin, "exec", "-u", "0", c.ID, "sh", "-c", wslRegStubScript)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(w, "agentbox: warning: could not install the reg.exe stand-in for Claude Code on WSL; dangerous rm commands keep their prompt in bypass mode: %v\n", dockerError(err, stderr.String()))
	}
}
