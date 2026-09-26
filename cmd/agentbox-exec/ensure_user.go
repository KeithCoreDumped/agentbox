//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
)

// passwdFile and groupFile are the NSS databases --ensure-user updates.
// Vars so tests can redirect them.
var (
	passwdFile = "/etc/passwd"
	groupFile  = "/etc/group"
)

const ensureShell = "/bin/sh"

var (
	geteuid    = os.Geteuid
	mkdirAll   = os.MkdirAll
	chown      = os.Chown
	lstat      = os.Lstat
	usernameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
)

// ensureUserMain implements `agentbox-exec --ensure-user UID GID`
// (design 02 §6): run as root, read USER/HOME from the environment
// (inherited from docker create), and idempotently append passwd/group
// entries so sudo can resolve the container's --user uid.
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
	user := os.Getenv("USER")
	if !validUsername(user) {
		fmt.Fprintf(os.Stderr, "agentbox-exec: invalid USER %q\n", user)
		return 90
	}
	home := os.Getenv("HOME")
	if !validHome(home) {
		fmt.Fprintf(os.Stderr, "agentbox-exec: invalid HOME %q\n", home)
		return 90
	}
	if geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "agentbox-exec: --ensure-user must run as root")
		return 90
	}
	if err := ensureUser(uid, gid, user, home); err != nil {
		fmt.Fprintf(os.Stderr, "agentbox-exec: --ensure-user: %v\n", err)
		return 90
	}
	return 0
}

func validUsername(name string) bool {
	return usernameRe.MatchString(name)
}

func validHome(home string) bool {
	return filepath.IsAbs(home) && home != "/" && !strings.ContainsAny(home, ":\n")
}

func ensureUser(uid, gid int, user, home string) error {
	if err := ensureGroupEntry(gid, user); err != nil {
		return err
	}
	if err := ensurePasswdEntry(uid, gid, user, home); err != nil {
		return err
	}
	return ensureHomeDir(home, uid, gid)
}

func ensurePasswdEntry(uid, gid int, user, home string) error {
	db, raw, err := readColonDB(passwdFile, 2)
	if err != nil {
		return err
	}
	if name, ok := db.byID[uid]; ok {
		if name == user && db.home[uid] == home {
			return nil
		}
		return fmt.Errorf("uid %d already exists as %q home %q", uid, name, db.home[uid])
	}
	if id, ok := db.byName[user]; ok {
		return fmt.Errorf("username %q already exists as uid %d", user, id)
	}
	line := fmt.Sprintf("%s:x:%d:%d::%s:%s", user, uid, gid, home, ensureShell)
	return appendColonLine(passwdFile, raw, line)
}

func ensureGroupEntry(gid int, user string) error {
	db, raw, err := readColonDB(groupFile, 2)
	if err != nil {
		return err
	}
	if _, ok := db.byID[gid]; ok {
		return nil
	}
	if id, ok := db.byName[user]; ok {
		return fmt.Errorf("group name %q already exists as gid %d", user, id)
	}
	line := fmt.Sprintf("%s:x:%d:", user, gid)
	return appendColonLine(groupFile, raw, line)
}

func ensureHomeDir(home string, uid, gid int) error {
	if err := mkdirAll(home, 0o755); err != nil {
		return err
	}
	fi, err := lstat(home)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot read ownership of %s", home)
	}
	if int(st.Uid) == uid && int(st.Gid) == gid {
		return nil
	}
	return chown(home, uid, gid)
}

type colonDB struct {
	byName map[string]int
	byID   map[int]string
	home   map[int]string
}

func readColonDB(path string, idField int) (*colonDB, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	db := &colonDB{byName: map[string]int{}, byID: map[int]string{}, home: map[int]string{}}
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
			if len(fields) > 5 {
				db.home[id] = fields[5]
			}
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
