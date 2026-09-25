//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
)

// passwdFile and groupFile are the NSS databases --ensure-user updates.
// Vars so tests can redirect them.
var (
	passwdFile = "/etc/passwd"
	groupFile  = "/etc/group"
)

const (
	ensureUserName = "agent"
	ensureHome     = "/home/agent"
	ensureShell    = "/bin/sh"
)

// ensureUserMain implements `agentbox-exec --ensure-user UID GID`
// (design 02 §6): run as root, idempotently append passwd/group entries
// so sudo can resolve the container's --user uid.
func ensureUserMain(uidStr, gidStr string) int {
	uid, err := strconv.Atoi(uidStr)
	if err != nil || uid < 0 {
		fmt.Fprintf(os.Stderr, "agentbox-exec: invalid uid %q\n", uidStr)
		return 90
	}
	gid, err := strconv.Atoi(gidStr)
	if err != nil || gid < 0 {
		fmt.Fprintf(os.Stderr, "agentbox-exec: invalid gid %q\n", gidStr)
		return 90
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "agentbox-exec: --ensure-user must run as root")
		return 90
	}
	if err := ensureUser(uid, gid); err != nil {
		fmt.Fprintf(os.Stderr, "agentbox-exec: --ensure-user: %v\n", err)
		return 90
	}
	return 0
}

func ensureUser(uid, gid int) error {
	if err := ensureGroupEntry(gid, uid); err != nil {
		return err
	}
	return ensurePasswdEntry(uid, gid)
}

func ensurePasswdEntry(uid, gid int) error {
	db, raw, err := readColonDB(passwdFile, 2)
	if err != nil {
		return err
	}
	if _, ok := db.byID[uid]; ok {
		return nil
	}
	name, err := pickName(db.byName, uid)
	if err != nil {
		return err
	}
	line := fmt.Sprintf("%s:x:%d:%d::%s:%s", name, uid, gid, ensureHome, ensureShell)
	return appendColonLine(passwdFile, raw, line)
}

func ensureGroupEntry(gid, uid int) error {
	db, raw, err := readColonDB(groupFile, 2)
	if err != nil {
		return err
	}
	if _, ok := db.byID[gid]; ok {
		return nil
	}
	name, err := pickName(db.byName, uid)
	if err != nil {
		return err
	}
	line := fmt.Sprintf("%s:x:%d:", name, gid)
	return appendColonLine(groupFile, raw, line)
}

func pickName(byName map[string]int, uid int) (string, error) {
	if _, taken := byName[ensureUserName]; !taken {
		return ensureUserName, nil
	}
	alt := fmt.Sprintf("%s-%d", ensureUserName, uid)
	if _, taken := byName[alt]; taken {
		return "", fmt.Errorf("usernames %q and %q already exist", ensureUserName, alt)
	}
	return alt, nil
}

type colonDB struct {
	byName map[string]int
	byID   map[int]string
}

func readColonDB(path string, idField int) (*colonDB, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	db := &colonDB{byName: map[string]int{}, byID: map[int]string{}}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) <= idField || fields[0] == "" {
			continue
		}
		id, err := strconv.Atoi(fields[idField])
		if err != nil {
			continue
		}
		if _, ok := db.byName[fields[0]]; !ok {
			db.byName[fields[0]] = id
		}
		if _, ok := db.byID[id]; !ok {
			db.byID[id] = fields[0]
		}
	}
	return db, raw, nil
}

func appendColonLine(path string, raw []byte, line string) error {
	perm := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		perm = fi.Mode().Perm()
	}
	out := raw
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(append([]byte{}, out...), '\n')
	} else {
		out = append([]byte{}, out...)
	}
	out = append(out, line...)
	out = append(out, '\n')
	return atomicfile.Write(path, out, perm)
}
