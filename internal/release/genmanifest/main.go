// Command genmanifest writes an immutable GHCR environment manifest
// from versioned migration definitions. Used by the image publish job.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/KeithCoreDumped/agentbox/internal/release"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "genmanifest: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("genmanifest", flag.ContinueOnError)
	epoch := fs.Int("epoch", 0, "compat epoch")
	revision := fs.Int("revision", 0, "target revision")
	fromRev := fs.Int("from-revision", 0, "last published revision (0 for the first of an epoch)")
	amd64 := fs.String("amd64", "", "linux/amd64 image digest")
	arm64 := fs.String("arm64", "", "linux/arm64 image digest")
	claude := fs.String("claude", "", "claude-code version")
	codex := fs.String("codex", "", "codex version")
	grok := fs.String("grok", "", "grok version")
	ccstatus := fs.String("ccstatusline", "", "ccstatusline version")
	defs := fs.String("migrations", "environment/migrations", "migration definitions directory")
	prevPath := fs.String("prev", "", "previous published manifest JSON")
	outPath := fs.String("out", "", "output path (stdout if empty)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	in := release.BuildInput{
		Epoch:          *epoch,
		Revision:       *revision,
		FromRevision:   *fromRev,
		DefinitionsDir: *defs,
		Images: map[string]release.ImageArch{
			"linux/amd64": {Digest: *amd64},
			"linux/arm64": {Digest: *arm64},
		},
		Components: map[string]release.Component{
			"claude":       {Version: *claude, Path: "/usr/local/bin/claude"},
			"codex":        {Version: *codex, Path: "/usr/local/bin/codex"},
			"grok":         {Version: *grok, Path: "/usr/local/bin/grok"},
			"ccstatusline": {Version: *ccstatus, Path: "/usr/local/bin/ccstatusline"},
		},
	}
	if *prevPath != "" {
		data, err := os.ReadFile(*prevPath)
		if err != nil {
			return err
		}
		prev, err := release.Parse(data)
		if err != nil {
			return fmt.Errorf("previous manifest: %w", err)
		}
		in.Prev = prev
	}
	m, err := release.Build(in)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if *outPath == "" {
		_, err = os.Stdout.Write(raw)
		return err
	}
	return os.WriteFile(*outPath, raw, 0o644)
}
