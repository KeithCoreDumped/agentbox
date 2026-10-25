package release

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// BuildInput is everything needed to emit a published environment manifest.
type BuildInput struct {
	Epoch        int
	Revision     int
	FromRevision int // last published revision; 0 for the first of an epoch
	Images       map[string]ImageArch
	Tools        map[string]Tool
	Components   map[string]Component
	Prev         *Manifest
	// DefinitionsDir is environment/migrations: default.json plus e<epoch>/*.json.
	DefinitionsDir string
}

type defaultFile struct {
	Steps []Step `json:"steps"`
}

// Build assembles an immutable environment manifest. Repo-defined
// migrations override hops from a previous manifest; missing sequential
// hops are filled from default.json (component + helper steps). The
// chain from FromRevision to Revision must be complete.
func Build(in BuildInput) (*Manifest, error) {
	if in.Epoch <= 0 || in.Revision <= 0 {
		return nil, fmt.Errorf("environment manifest is missing epoch/revision")
	}
	images := in.Images
	if images == nil {
		images = map[string]ImageArch{}
	}
	for plat, img := range images {
		if strings.TrimSpace(img.Digest) == "" {
			return nil, fmt.Errorf("image digest for %s is empty", plat)
		}
	}
	components := in.Components
	if components == nil {
		components = map[string]Component{}
	}

	tools := in.Tools
	if tools == nil {
		tools = DefaultTools()
	}
	if err := ValidateTools(tools); err != nil {
		return nil, err
	}
	defs, err := loadDefinitions(in.DefinitionsDir, in.Epoch)
	if err != nil {
		return nil, err
	}
	byFrom := map[int]Migration{}
	if in.Prev != nil && in.Prev.CompatEpoch == in.Epoch {
		for _, m := range in.Prev.Migrations {
			byFrom[m.From] = m
		}
	}
	for _, m := range defs.migrations {
		byFrom[m.From] = m
	}

	var chain []Migration
	if in.Revision > 1 {
		cur := 1
		for cur < in.Revision {
			m, ok := byFrom[cur]
			if !ok {
				next := cur + 1
				m, err = defaultMigration(defs.defaultSteps, cur, next, components)
				if err != nil {
					return nil, fmt.Errorf("missing migration chain from revision %d toward %d: %w", cur, in.Revision, err)
				}
			}
			if m.To <= cur {
				return nil, fmt.Errorf("missing migration chain from revision %d toward %d", cur, in.Revision)
			}
			if m.ID == "" {
				m.ID = fmt.Sprintf("%04d_to_%04d", m.From, m.To)
			}
			m.Steps = fillStepVersions(m.Steps, components)
			chain = append(chain, m)
			cur = m.To
		}
		if cur != in.Revision {
			return nil, fmt.Errorf("migration chain from 1 overshoots target %d (landed at %d)", in.Revision, cur)
		}
	}

	if in.FromRevision > 0 && in.FromRevision < in.Revision {
		if err := requireChain(chain, in.FromRevision, in.Revision); err != nil {
			return nil, err
		}
	}

	if chain == nil {
		chain = []Migration{}
	}

	checksums := map[string]string{}
	for plat, img := range images {
		checksums["images/"+plat] = img.Digest
	}
	for name, t := range tools {
		raw, err := json.Marshal(t)
		if err != nil {
			return nil, err
		}
		checksums["tool:"+name] = ChecksumBytes(raw)
	}
	for _, m := range chain {
		raw, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		checksums["migration:"+m.ID] = ChecksumBytes(raw)
	}

	return &Manifest{
		SchemaVersion: SchemaVersion,
		CompatEpoch:   in.Epoch,
		Revision:      in.Revision,
		Images:        images,
		Components:    components,
		Tools:         tools,
		Migrations:    chain,
		Checksums:     checksums,
	}, nil
}

type definitions struct {
	defaultSteps []Step
	migrations   []Migration
}

func loadDefinitions(dir string, epoch int) (definitions, error) {
	var out definitions
	if dir == "" {
		return out, nil
	}
	defPath := filepath.Join(dir, "default.json")
	if data, err := os.ReadFile(defPath); err == nil {
		var df defaultFile
		if err := json.Unmarshal(data, &df); err != nil {
			return out, fmt.Errorf("read %s: %w", defPath, err)
		}
		out.defaultSteps = df.Steps
	} else if !os.IsNotExist(err) {
		return out, err
	}

	epochDir := filepath.Join(dir, fmt.Sprintf("e%d", epoch))
	entries, err := os.ReadDir(epochDir)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(epochDir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return out, err
		}
		var m Migration
		if err := json.Unmarshal(data, &m); err != nil {
			return out, fmt.Errorf("read %s: %w", path, err)
		}
		if m.From <= 0 || m.To <= m.From {
			return out, fmt.Errorf("%s: invalid from/to", path)
		}
		if m.ID == "" {
			m.ID = strings.TrimSuffix(e.Name(), ".json")
		}
		out.migrations = append(out.migrations, m)
	}
	return out, nil
}

func defaultMigration(steps []Step, from, to int, comps map[string]Component) (Migration, error) {
	if len(steps) == 0 {
		return Migration{}, fmt.Errorf("no default migration steps")
	}
	id := fmt.Sprintf("%04d_to_%04d", from, to)
	return Migration{
		From:  from,
		To:    to,
		ID:    id,
		Steps: fillStepVersions(cloneSteps(steps), comps),
	}, nil
}

func cloneSteps(steps []Step) []Step {
	out := make([]Step, len(steps))
	for i, s := range steps {
		out[i] = s
		out[i].Check = append([]string(nil), s.Check...)
		out[i].Apply = append([]string(nil), s.Apply...)
		out[i].Verify = append([]string(nil), s.Verify...)
	}
	return out
}

func fillStepVersions(steps []Step, comps map[string]Component) []Step {
	repl := strings.NewReplacer(
		"{{claude}}", comps["claude"].Version,
		"{{codex}}", comps["codex"].Version,
		"{{grok}}", comps["grok"].Version,
		"{{ccstatusline}}", comps["ccstatusline"].Version,
	)
	out := cloneSteps(steps)
	for i := range out {
		out[i].Check = replaceArgs(out[i].Check, repl)
		out[i].Apply = replaceArgs(out[i].Apply, repl)
		out[i].Verify = replaceArgs(out[i].Verify, repl)
	}
	return out
}

func replaceArgs(args []string, repl *strings.Replacer) []string {
	if len(args) == 0 {
		return args
	}
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = repl.Replace(a)
	}
	return out
}

func requireChain(migrations []Migration, from, to int) error {
	if to < from {
		return fmt.Errorf("target revision %d is behind current revision %d", to, from)
	}
	if to == from {
		return nil
	}
	byFrom := map[int]Migration{}
	for _, m := range migrations {
		byFrom[m.From] = m
	}
	cur := from
	for cur < to {
		m, ok := byFrom[cur]
		if !ok || m.To <= cur {
			return fmt.Errorf("missing migration chain from revision %d toward %d", cur, to)
		}
		cur = m.To
	}
	if cur != to {
		return fmt.Errorf("migration chain from %d overshoots target %d (landed at %d)", from, to, cur)
	}
	return nil
}
