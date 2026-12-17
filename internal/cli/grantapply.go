package cli

import (
	"io"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Adapter between `grant apply` / `grant edit` and container.ApplyGrant.
// Tests replace both functions.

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
	// grantInPlace: only the network attachment differs (mac_address);
	// applying reconnects the network and keeps the container.
	grantInPlace
)

// grantApplyStatus is what applying the grant of a workspace needs.
type grantApplyStatus struct {
	need grantApplyNeed
	// changes says why the container must be replaced (grantNeedsContainer).
	changes []string
	// resume reports an unfinished grant apply that must be resumed.
	resume bool
	// busy reports sessions holding the workspace; applying waits for them.
	busy bool
}

// grantApplyState reports what applying the grant of (root, profile) needs,
// including host drift (CUDA, uv Python directory, conda prefix, device
// gid, user uid). It does not change the container, and active sessions
// do not prevent it.
var grantApplyState = func(root, profile string) (grantApplyStatus, error) {
	plan, err := planApplyGrant(root, profile)
	if err != nil {
		return grantApplyStatus{}, err
	}
	s := grantApplyStatus{need: grantInEffect, changes: plan.Actions, resume: plan.ResumeOnly(), busy: plan.Busy()}
	switch {
	case plan.NotCreated():
		s.need = grantNotCreated
	case plan.InPlace():
		s.need = grantInPlace
	case plan.Pending():
		s.need = grantNeedsContainer
	}
	return s, nil
}

// workspaceSessions lists the sessions holding (root, profile).
var workspaceSessions = func(root, profile string) []container.Session {
	res, err := container.InspectWorkspace(workspace.ID(root, profile))
	if err != nil {
		return nil
	}
	return container.ActiveSessions(res)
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
