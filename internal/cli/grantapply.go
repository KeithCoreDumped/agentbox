package cli

import (
	"io"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Adapter between `grant apply` / `grant edit` and the container side.
// The container-replacement plan supplies container.ApplyGrant; at merge,
// replace the two functions below and keep their callers unchanged.

type grantApplyNeed int

const (
	// grantNotCreated: no container yet; the grant applies at creation.
	grantNotCreated grantApplyNeed = iota
	// grantInEffect: the container already matches the grant (session-level
	// keys such as permission apply on the next invocation).
	grantInEffect
	// grantNeedsContainer: creation parameters differ; applying replaces
	// the container while keeping its writable layer.
	grantNeedsContainer
)

// grantApplyState reports what applying the grant of (root, profile) needs.
// It only reads local state and Docker inspect results.
var grantApplyState = func(root, profile string) (grantApplyNeed, error) {
	cfg, err := config.Load()
	if err != nil {
		return 0, err
	}
	id := workspace.ID(root, profile)
	st, err := envstate.Load(id)
	if err != nil {
		return 0, err
	}
	c, err := container.Find(id)
	if err != nil {
		return 0, err
	}
	if c == nil {
		return grantNotCreated, nil
	}
	if container.EvaluateExisting(root, profile, cfg.Image.Ref(), c, st).Recreate {
		return grantNeedsContainer, nil
	}
	return grantInEffect, nil
}

// applyGrant applies the grant to the existing container. Until
// container.ApplyGrant exists it uses the mechanism upgrade has always used
// for grant changes: container.Upgrade snapshot-recreates the container when
// creation parameters changed. Note that this also applies any pending
// same-epoch environment migration, exactly as `agentbox upgrade` would.
var applyGrant = func(root, profile string, progress io.Writer) (*container.Info, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return container.Upgrade(root, profile, cfg.Image.Ref(), container.UpgradeOptions{}, progress)
}
