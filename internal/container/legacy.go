package container

import (
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// Migration from the legacy container layout. `agentbox upgrade` runs it:
//   - retained generations are listed and removed after confirmation;
//   - unfinished rollback journals are abandoned (the active container
//     stays), unfinished remove journals are completed, and unfinished
//     recreate/rebuild/reset journals are abandoned after removing their
//     never-activated new container;
//   - a container with the earlier name and run directory layout is
//     replaced once (its writable layer saved); a snapshot chain beyond
//     maxSnapshotLayers is flattened to base + 1 layer.

// legacyJournal reports an operation journal written by an earlier CLI.
func legacyJournal(op *envstate.Operation) bool {
	if op == nil {
		return false
	}
	switch op.Kind {
	case envstate.OpRollback, envstate.OpRemove, envstate.OpRecreate:
		return true
	case envstate.OpRebuild, envstate.OpReset:
		return op.Command == ""
	}
	return false
}

// legacyFindings lists earlier-version state that upgrade migrates.
func legacyFindings(st *envstate.File, c Info) []string {
	var out []string
	if n := len(oldGenerationRecords(st)); n > 0 {
		out = append(out, fmt.Sprintf("%d old containers from an earlier Agentbox version remain", n))
	}
	if c.LegacyLayout() {
		out = append(out, "container name and run directory use an earlier layout")
	}
	return out
}

func oldGenerationRecords(st *envstate.File) []int {
	if st == nil {
		return nil
	}
	var gens []int
	for k := range st.Generations {
		n, err := strconv.Atoi(k)
		if err == nil && n != st.ActiveGeneration {
			gens = append(gens, n)
		}
	}
	sort.Ints(gens)
	return gens
}

// oldContainer is one container of an earlier generation.
type oldContainer struct {
	generation int
	info       *Info // nil when the record's container is already gone
	record     envstate.Generation
}

// oldContainers lists earlier-generation containers of the workspace: the
// state's retained records plus any other container labelled for the
// workspace that is not the active one.
func oldContainers(id string, st *envstate.File, active *Info) ([]oldContainer, error) {
	var out []oldContainer
	seen := map[string]bool{}
	if active != nil {
		seen[active.ID] = true
	}
	for _, n := range oldGenerationRecords(st) {
		g, _ := st.Generation(n)
		oc := oldContainer{generation: n, record: g}
		if g.ContainerID != "" {
			c, err := inspectByNameOrID(g.ContainerID)
			if err != nil && !noSuchContainer(err) {
				return nil, err
			}
			if c != nil && c.WorkspaceID() == id && c.Labels[LabelManaged] == "true" && !seen[c.ID] {
				oc.info = c
				seen[c.ID] = true
			}
		}
		out = append(out, oc)
	}
	infos, err := ListWorkspace(id)
	if err != nil {
		return nil, err
	}
	for i := range infos {
		c := infos[i]
		if seen[c.ID] || c.Labels[LabelManaged] != "true" {
			continue
		}
		// A replacement in progress owns its new container.
		if st != nil && st.Operation != nil && c.SameID(st.Operation.CandidateID) {
			continue
		}
		seen[c.ID] = true
		out = append(out, oldContainer{generation: c.Generation(), info: &c})
	}
	return out, nil
}

func (o oldContainer) describe() string {
	name := o.record.Name
	created := o.record.CreatedAt
	ver := fmt.Sprintf("unversioned (epoch %d)", o.record.CompatEpoch)
	if o.record.Revision > 0 {
		ver = fmt.Sprintf("e%d-r%d", o.record.CompatEpoch, o.record.Revision)
	}
	if o.info != nil {
		name = o.info.Name
		if o.info.Created != "" {
			created = o.info.Created
		}
		if v := o.info.Version(); v.Versioned() {
			ver = v.String()
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, created); err == nil {
		created = t.Local().Format("2006-01-02 15:04")
	}
	return fmt.Sprintf("%s  created %s  environment %s", name, created, ver)
}

// oldContainersPrompt asks before deleting earlier generations: they may
// hold user changes, so they are never removed silently.
func oldContainersPrompt(id string, olds []oldContainer) *Prompt {
	var items []string
	for _, o := range olds {
		if o.info != nil {
			items = append(items, o.describe())
		}
	}
	if len(items) == 0 {
		return nil
	}
	return &Prompt{
		Kind:      "old-containers",
		Workspace: id,
		Summary:   "Agentbox keeps one container per workspace now. These containers from an earlier version may contain changes that exist nowhere else:",
		Items:     items,
		Question:  fmt.Sprintf("Remove %d old containers?", len(items)),
	}
}

// removeOldContainers deletes earlier generations and their run
// directories and drops their records.
func removeOldContainers(id string, st *envstate.File, olds []oldContainer, progress io.Writer) error {
	for _, o := range olds {
		if o.info != nil {
			if held, err := heldExecLocks(*o.info); err != nil {
				return err
			} else if len(held) > 0 {
				return ErrActiveExec
			}
			if err := Remove(o.info.ID); err != nil && !noSuchContainer(err) {
				return err
			}
			fmt.Fprintf(progress, "agentbox: removed old container %s\n", o.info.Name)
			removeRunDir(o.info.RunDir(), "", progress)
		}
		if o.record.Name == "" || (filepath.Base(o.record.Name) == o.record.Name && o.record.Name != "." && o.record.Name != "..") {
			removeRunDir(legacyRunDir(o.record), "", progress)
		}
		if st != nil && o.generation != 0 && o.generation != st.ActiveGeneration {
			st.DeleteGeneration(o.generation)
		}
	}
	if st != nil {
		return envstate.Save(id, st)
	}
	return nil
}

func legacyRunDir(g envstate.Generation) string {
	if g.RunDir != "" {
		return g.RunDir
	}
	if g.Name == "" {
		return ""
	}
	return paths.RunDir(g.Name)
}

// settleLegacyJournal resolves an operation journal written by an earlier
// CLI so the workspace can be migrated (docs/design/upgrade-and-migration.md §9).
// The active container stays.
func settleLegacyJournal(id string, st *envstate.File, active *Info, progress io.Writer) error {
	op := st.Operation
	if !legacyJournal(op) {
		return nil
	}
	switch op.Kind {
	case envstate.OpRemove:
		if g, ok := st.Generation(op.TargetGeneration); ok && op.TargetGeneration != st.ActiveGeneration {
			var info *Info
			if g.ContainerID != "" {
				c, err := inspectByNameOrID(g.ContainerID)
				if err != nil && !noSuchContainer(err) {
					return err
				}
				if c != nil && c.WorkspaceID() == id {
					info = c
				}
			}
			st.Operation = nil
			if err := removeOldContainers(id, st, []oldContainer{{generation: op.TargetGeneration, info: info, record: g}}, progress); err != nil {
				st.Operation = op
				return err
			}
		}
		fmt.Fprintln(progress, "agentbox: completed an unfinished removal from an earlier Agentbox version")
	case envstate.OpRollback:
		fmt.Fprintln(progress, "agentbox: abandoned an unfinished rollback from an earlier Agentbox version; the current container is kept")
	default:
		// recreate, rebuild or reset: the new container never became
		// active. Remove it; the active container is untouched.
		for _, ref := range []string{op.CandidateID, op.CandidateName} {
			if ref == "" {
				continue
			}
			c, err := inspectByNameOrID(ref)
			if err != nil && !noSuchContainer(err) {
				return err
			}
			if c != nil && c.WorkspaceID() == id && (active == nil || c.ID != active.ID) {
				if err := Remove(c.ID); err != nil && !noSuchContainer(err) {
					return err
				}
				removeRunDir(c.RunDir(), "", progress)
			}
		}
		if _, ok := st.Generation(op.CandidateGeneration); ok && op.CandidateGeneration != st.ActiveGeneration {
			st.DeleteGeneration(op.CandidateGeneration)
		}
		fmt.Fprintln(progress, "agentbox: abandoned an unfinished container replacement from an earlier Agentbox version; the current container is kept")
	}
	if active != nil && op.OldRunning && !active.Running() {
		if err := Start(active.ID); err == nil {
			active.State = "running"
		}
	}
	st.Operation = nil
	return envstate.Save(id, st)
}
