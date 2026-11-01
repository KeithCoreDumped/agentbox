package cli

import (
	"io"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
)

// Adapter between `grant apply` / `grant edit` and container.ApplyGrant
// (plan 261102-container-replacement §2). Tests replace both functions.

type grantApplyNeed int

const (
	// grantNotCreated: no container yet; the grant applies at creation.
	grantNotCreated grantApplyNeed = iota
	// grantInEffect: the container already matches the grant and the host
	// (session-level keys such as permission apply on the next invocation).
	grantInEffect
	// grantNeedsContainer: the grant or host-derived resources differ from
	// the container; applying replaces it while keeping its writable layer.
	grantNeedsContainer
)

// grantApplyState reports what applying the grant of (root, profile) needs,
// including host drift (CUDA, uv Python directory, conda prefix, device
// gid, user uid). It does not change the container.
var grantApplyState = func(root, profile string) (grantApplyNeed, error) {
	plan, err := planApplyGrant(root, profile)
	if err != nil {
		return 0, err
	}
	switch {
	case plan.NotCreated():
		return grantNotCreated, nil
	case plan.Pending():
		return grantNeedsContainer, nil
	}
	return grantInEffect, nil
}

var planApplyGrant = func(root, profile string) (*container.Plan, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return container.PlanApplyGrant(root, profile, cfg.Image.Ref())
}

// applyGrant applies the grant to the existing container.
var applyGrant = func(root, profile string, opts container.Options, progress io.Writer) (*container.ApplyResult, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return container.ApplyGrant(root, profile, cfg.Image.Ref(), opts, progress)
}
