package replay

import (
	"fmt"
	"strings"
)

// Report is the four-group replay result.
type Report struct {
	Restored          []Item `json:"restored"`
	RestoredDifferent []Item `json:"restoredDifferent"`
	NotMigrated       []Item `json:"notMigrated"`
	Failed            []Item `json:"failed"`
	// BackupDir holds backups, report.txt and (after success) the journal.
	BackupDir string `json:"backupDir"`
	// Unavailable repeats Plan.Unavailable.
	Unavailable string `json:"unavailable,omitempty"`
	// Outcome records what happened after a replay with failed items:
	// OutcomeAccepted or OutcomeRestored; empty until decided.
	Outcome string `json:"outcome,omitempty"`
}

// Outcomes of a replay with failed items (Accept, Discard).
const (
	// OutcomeAccepted: the new container is used despite the failures.
	OutcomeAccepted = "accepted"
	// OutcomeRestored: the new container was removed and the old one
	// stays active; nothing changed.
	OutcomeRestored = "restored"
)

// Item is one report line.
type Item struct {
	Kind       string `json:"kind"` // apt, apt-remove, npm, pip, file, etc, usr, deb, check
	Name       string `json:"name"`
	OldVersion string `json:"oldVersion,omitempty"`
	NewVersion string `json:"newVersion,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Backup     string `json:"backup,omitempty"`
	// Retry is a command to run in the new container (e.g. through
	// `agentbox exec`) after accepting the failures. "agentbox upgrade"
	// marks items only a new replay can retry.
	Retry string `json:"retry,omitempty"`
}

// OK reports that no item failed; only then may the old container go.
func (r *Report) OK() bool { return len(r.Failed) == 0 }

func (r *runner) report(post *Snapshot) *Report {
	p := r.j.Plan
	rep := &Report{BackupDir: r.j.BackupDir, Unavailable: p.Unavailable}
	if p.Unavailable != "" {
		rep.NotMigrated = append(rep.NotMigrated, Item{Kind: "system", Name: "system changes",
			Reason: "not determined: " + p.Unavailable})
		return rep
	}
	failed := func(key string, it Item) bool {
		s := r.step(key)
		if s == nil || s.Status != stepDone {
			if s != nil && s.Error != "" {
				it.Reason = s.Error
			} else if it.Reason == "" {
				it.Reason = "not attempted"
			}
			rep.Failed = append(rep.Failed, it)
			return true
		}
		return false
	}
	for _, a := range p.AptInstall {
		it := Item{Kind: "apt", Name: a.Name, OldVersion: a.Version, Retry: "sudo apt-get install -y " + a.Name}
		if failed("apt-install:"+a.Name, it) {
			continue
		}
		installed := a.Name
		note := ""
		if s := r.step("apt-install:" + a.Name); s != nil && strings.HasPrefix(s.Note, providedBy) {
			installed = strings.TrimPrefix(s.Note, providedBy)
			note = s.Note + " in the new base"
		}
		pkg, ok := post.Packages[installed]
		if !ok {
			it.Reason = "apt reported success but the package is not installed"
			rep.Failed = append(rep.Failed, it)
			continue
		}
		it.Retry = ""
		it.NewVersion = pkg.Version
		if note != "" {
			it.Reason = note
			it.NewVersion = installed + " " + pkg.Version
			rep.RestoredDifferent = append(rep.RestoredDifferent, it)
		} else if pkg.Version != a.Version {
			it.Reason = "new base version"
			rep.RestoredDifferent = append(rep.RestoredDifferent, it)
		} else {
			rep.Restored = append(rep.Restored, it)
		}
	}
	for _, a := range p.AptRemove {
		it := Item{Kind: "apt-remove", Name: a.Name, OldVersion: a.Version, Retry: "sudo apt-get remove -y " + a.Name}
		if failed("apt-remove:"+a.Name, it) {
			continue
		}
		if _, ok := post.Packages[a.Name]; ok {
			it.Reason = "apt reported success but the package is still installed"
			rep.Failed = append(rep.Failed, it)
			continue
		}
		it.Retry = ""
		if s := r.step("apt-remove:" + a.Name); s != nil && s.Note != "" {
			it.Reason = s.Note
		}
		rep.Restored = append(rep.Restored, it)
	}
	lang := func(kind string, ch []LangChange, current func(string) (string, bool), retry func(LangChange) string) {
		for _, c := range ch {
			key := kind + ":" + c.Name
			it := Item{Kind: kind, Name: c.Name, OldVersion: c.Version, Retry: retry(c)}
			if failed(key, it) {
				continue
			}
			v, ok := current(c.Name)
			if !ok {
				it.Reason = kind + " reported success but the package is not installed"
				rep.Failed = append(rep.Failed, it)
				continue
			}
			it.Retry = ""
			it.NewVersion = v
			if s := r.step(key); s != nil && s.Note != "" && s.Note != "already in the new base" {
				it.Reason = s.Note
			}
			if v != c.Version {
				if it.Reason == "" {
					it.Reason = "a different version is installed"
				}
				rep.RestoredDifferent = append(rep.RestoredDifferent, it)
			} else {
				rep.Restored = append(rep.Restored, it)
			}
		}
	}
	lang("npm", p.Npm, func(n string) (string, bool) {
		pkg, ok := post.Npm[n]
		return pkg.Version, ok
	}, func(c LangChange) string { return "sudo npm install -g " + c.Name + "@" + c.Version })
	lang("pip", p.Pip, func(n string) (string, bool) {
		pkg, ok := post.Pip[NormalizePipName(n)]
		return pkg.Version, ok
	}, func(c LangChange) string {
		return "sudo python3 -m pip install --break-system-packages " + c.Name + "==" + c.Version
	})

	copyList, conflict := r.conflicts()
	isConflict := map[string]bool{}
	for _, c := range conflict {
		isConflict[c] = true
	}
	for _, c := range p.Copy {
		if isConflict[c.Path] {
			if c.Type == "d" {
				continue
			}
			it := Item{Kind: "file", Name: c.Path, Reason: "already exists in the new base; the old version is backed up", Backup: r.backups[c.Path]}
			if s := r.step(keyConflicts); s == nil || s.Status != stepDone {
				it.Backup = ""
				it.Reason = "already exists in the new base; backup failed"
				if s != nil && s.Error != "" {
					it.Reason += ": " + s.Error
				}
				it.Retry = "agentbox upgrade"
				rep.Failed = append(rep.Failed, it)
				continue
			}
			rep.NotMigrated = append(rep.NotMigrated, it)
		}
	}
	if len(copyList) > 0 {
		s := r.step(keyFiles)
		for _, c := range p.Copy {
			if isConflict[c.Path] || c.Type == "d" {
				continue
			}
			it := Item{Kind: "file", Name: c.Path}
			if s == nil || s.Status != stepDone {
				it.Reason = "copy failed"
				if s != nil && s.Error != "" {
					it.Reason += ": " + s.Error
				}
				it.Retry = "agentbox upgrade"
				rep.Failed = append(rep.Failed, it)
				continue
			}
			got, ok := post.Files[c.Path]
			if !ok {
				it.Reason = "missing in the new container after copy"
				it.Retry = "agentbox upgrade"
				rep.Failed = append(rep.Failed, it)
				continue
			}
			if old := r.oldFile(c.Path); old != nil && !sameEntry(*old, got) {
				it.Reason = "differs from the old container after copy"
				it.Retry = "agentbox upgrade"
				rep.Failed = append(rep.Failed, it)
				continue
			}
			rep.Restored = append(rep.Restored, it)
		}
	}
	for _, k := range []string{keyCA, keyLdconfig, keyAudit} {
		if s := r.step(k); s != nil && s.Status != stepDone {
			cmd := strings.TrimPrefix(strings.TrimPrefix(k, "post:"), "check:")
			retry := "sudo " + cmd
			if k == keyAudit {
				retry = "sudo dpkg --audit && sudo apt-get check"
			}
			rep.Failed = append(rep.Failed, Item{Kind: "check", Name: cmd, Reason: s.Error, Retry: retry})
		}
	}

	backupItem := func(kind string, c PathChange, what string) {
		it := Item{Kind: kind, Name: c.Path}
		switch c.Kind {
		case KindDeleted:
			it.Reason = "deleted in the old container; the new base keeps its own version"
		default:
			it.Reason = what + "; not migrated"
			it.Backup = r.backups[c.Path]
			if !r.j.BackupDone {
				it.Backup = ""
			}
		}
		rep.NotMigrated = append(rep.NotMigrated, it)
	}
	for _, c := range p.Etc {
		what := "modified"
		if c.Kind == KindAdded {
			what = "added"
		}
		backupItem("etc", c, what+" in /etc")
	}
	for _, c := range p.Usr {
		backupItem("usr", c, "file not owned by any dpkg package")
	}
	for _, c := range p.LocalBase {
		backupItem("file", c, "base file modified")
	}
	for _, d := range p.Debs {
		rep.NotMigrated = append(rep.NotMigrated, Item{Kind: "deb", Name: d.Name, OldVersion: d.Version,
			Reason: "not installed from an apt source (local .deb); reinstall it manually"})
	}
	for _, n := range p.NpmLinks {
		rep.NotMigrated = append(rep.NotMigrated, Item{Kind: "npm", Name: n.Name, OldVersion: n.Version,
			Reason: "global link to " + n.Link + "; run `npm link` again"})
	}
	for _, n := range p.NpmRemoved {
		rep.NotMigrated = append(rep.NotMigrated, Item{Kind: "npm", Name: n.Name, OldVersion: n.Version,
			Reason: "removed in the old container; not removed from the new base"})
	}
	for _, n := range p.PipRemoved {
		rep.NotMigrated = append(rep.NotMigrated, Item{Kind: "pip", Name: n.Name, OldVersion: n.Version,
			Reason: "removed in the old container; not removed from the new base"})
	}
	return rep
}

func (r *runner) oldFile(p string) *File {
	// The plan keeps only type and size; content is compared through the
	// source snapshot when the caller supplied it.
	if r.src == nil {
		return nil
	}
	if f, ok := r.src.Files[p]; ok {
		return &f
	}
	return nil
}

// String renders the report for the terminal and report.txt.
func (r *Report) String() string {
	var b strings.Builder
	group := func(title string, items []Item) {
		fmt.Fprintf(&b, "%s (%d)\n", title, len(items))
		for _, it := range items {
			line := "  " + it.Kind + " " + it.Name
			switch {
			case it.OldVersion != "" && it.NewVersion != "" && it.OldVersion != it.NewVersion:
				line += " " + it.OldVersion + " -> " + it.NewVersion
			case it.NewVersion != "":
				line += " " + it.NewVersion
			case it.OldVersion != "":
				line += " " + it.OldVersion
			}
			if it.Reason != "" {
				line += ": " + it.Reason
			}
			b.WriteString(line + "\n")
			if it.Backup != "" {
				b.WriteString("      backup: " + it.Backup + "\n")
			}
			if it.Retry != "" {
				b.WriteString("      retry: " + it.Retry + "\n")
			}
		}
	}
	group("Restored", r.Restored)
	group("Restored with a different version", r.RestoredDifferent)
	group("Not migrated", r.NotMigrated)
	group("Failed", r.Failed)
	if r.BackupDir != "" {
		fmt.Fprintf(&b, "Backups and this report: %s\n", r.BackupDir)
	}
	b.WriteString(r.outcomeText())
	return b.String()
}

func (r *Report) outcomeText() string {
	if r.OK() {
		return ""
	}
	return outcomeNote(r.Outcome, len(r.Failed), r.firstRetry())
}

// outcomeNote ends the report of a replay with failed items. failed < 0
// means the count is not known (finishing an interrupted restore).
func outcomeNote(outcome string, failed int, retry string) string {
	what := "some items"
	if failed >= 0 {
		what = plural(failed, "item", "items")
	}
	switch outcome {
	case OutcomeAccepted:
		s := fmt.Sprintf("The new container is used although %s failed to replay. Run the retry commands above in it", what)
		if retry != "" {
			s += ", for example `agentbox exec -- " + retry + "`"
		}
		return s + ".\n"
	case OutcomeRestored:
		return fmt.Sprintf("Nothing was changed: %s failed to replay, so the new container was removed and the old container is active again. "+
			"Fix the failed items in the old container (for example through `agentbox exec`) or undo those changes there, "+
			"then rerun `agentbox upgrade` to start a new replay.\n", what)
	}
	return ""
}

func (r *Report) firstRetry() string {
	for _, it := range r.Failed {
		if it.Retry != "" && it.Retry != "agentbox upgrade" {
			return it.Retry
		}
	}
	return ""
}
