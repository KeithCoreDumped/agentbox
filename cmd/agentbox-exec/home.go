//go:build darwin || linux

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/KeithCoreDumped/agentbox/internal/homes"
)

// homeMain implements the helper-container filesystem operations used
// to manage agentbox-homes-v1. It never runs an agent CLI.
func homeMain(args []string) int {
	if len(args) == 0 {
		return homeUsage()
	}
	switch args[0] {
	case "--home-init":
		if len(args) != 4 || os.Geteuid() != 0 {
			return homeUsage()
		}
		uid, err1 := strconv.Atoi(args[2])
		gid, err2 := strconv.Atoi(args[3])
		if err1 != nil || err2 != nil {
			return homeUsage()
		}
		if err := homes.InitRoot(args[1], uid, gid); err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: --home-init: %v\n", err)
			return 90
		}
		return 0
	case "--home-ensure":
		if len(args) != 6 {
			return homeUsage()
		}
		ident := homes.Identity{
			SchemaVersion: homes.IdentitySchema,
			Layout:        args[5],
			Workspace:     args[3],
			Profile:       args[4],
			WorkspaceID:   args[2],
		}
		if err := homes.EnsureEntry(args[1], ident); err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: --home-ensure: %v\n", err)
			return 90
		}
		return 0
	case "--home-stat":
		if len(args) != 3 {
			return homeUsage()
		}
		ent, err := homes.StatEntry(args[1], args[2])
		if err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: --home-stat: %v\n", err)
			return 90
		}
		return writeJSON(os.Stdout, ent)
	case "--home-list":
		if len(args) != 2 {
			return homeUsage()
		}
		ents, err := homes.ListEntries(args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: --home-list: %v\n", err)
			return 90
		}
		if ents == nil {
			ents = []homes.Entry{}
		}
		return writeJSON(os.Stdout, ents)
	case "--home-rm":
		if len(args) != 3 {
			return homeUsage()
		}
		if err := homes.RemoveEntry(args[1], args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: --home-rm: %v\n", err)
			return 90
		}
		return 0
	case "--home-export":
		if len(args) != 3 {
			return homeUsage()
		}
		if err := homes.WriteTar(args[1], args[2], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: --home-export: %v\n", err)
			return 90
		}
		return 0
	case "--home-import":
		if len(args) != 2 && len(args) != 4 {
			return homeUsage()
		}
		replace, expectedID := false, ""
		if len(args) == 4 {
			if args[2] != "--replace" || !homes.ValidID(args[3]) {
				return homeUsage()
			}
			replace, expectedID = true, args[3]
		}
		id, err := homes.ImportTar(args[1], os.Stdin, replace, expectedID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: --home-import: %v\n", err)
			return 90
		}
		return writeJSON(os.Stdout, map[string]string{"id": id})
	case "--home-restore":
		if len(args) != 2 {
			return homeUsage()
		}
		if err := homes.RestoreVolumeTar(args[1], os.Stdin); err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: --home-restore: %v\n", err)
			return 90
		}
		return 0
	default:
		return homeUsage()
	}
}

func writeJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(os.Stderr, "agentbox-exec: %v\n", err)
		return 90
	}
	return 0
}

func homeUsage() int {
	fmt.Fprintln(os.Stderr, "agentbox-exec: usage: agentbox-exec -- CMD [ARGS...] | agentbox-exec --kill EXEC-ID | agentbox-exec --aux-protocol | agentbox-exec --ensure-user UID GID | agentbox-exec --home-ensure ROOT ID WORKSPACE PROFILE LAYOUT | agentbox-exec --home-list ROOT")
	return 90
}
