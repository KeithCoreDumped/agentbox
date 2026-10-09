package container

import (
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
)

func GatewayEnabled(c Info) (bool, error) {
	if c.Labels[LabelNetwork] != "proxy" {
		return false, nil
	}
	a, s, e := proxy.LoadActive(paths.ProxyDir())
	if e != nil {
		return false, e
	}
	if a.Status != "ready" {
		return false, fmt.Errorf("proxy active version is not ready")
	}
	return s.Config.Gateway.Enable, nil
}
func RegisterGateway(c Info, id, cli string, credentials []proxy.Credential) (map[string]string, func(), error) {
	unlock, e := fslock.LockShared(paths.ProxyLock())
	if e != nil {
		return nil, nil, e
	}
	defer unlock()
	a, s, e := proxy.LoadActive(paths.ProxyDir())
	if e != nil || a.Status != "ready" || !s.Config.Gateway.Enable || !proxyKeeperReady(a.Digest) {
		return nil, nil, fmt.Errorf("proxy gateway is not ready")
	}
	alive, e := Running(c.ID)
	if e != nil || !alive {
		return nil, nil, fmt.Errorf("gateway workspace is not running")
	}
	store := proxy.NewStore(paths.ProxyDir())
	release, e := store.SessionLock(c.Name, id)
	if e != nil {
		return nil, nil, e
	}
	tokens, e := store.Register(proxy.Index{Container: c.Name, ContainerID: c.ID, ExecID: id, Digest: a.Digest}, cli, c.WorkspaceID(), credentials)
	if e != nil {
		_ = release()
		return nil, nil, e
	}
	cleanup := func() { store.Revoke(c.Name, id); _ = release() }
	return tokens, cleanup, nil
}
