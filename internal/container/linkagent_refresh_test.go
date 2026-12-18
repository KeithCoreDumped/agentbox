package container

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

// stubLinkRefresh replaces the daemon, container list, cache and registration
// steps of RefreshUVLinks and records the registered container names.
func stubLinkRefresh(t *testing.T, replaced bool, infos []Info, cache uvcache.State, fail string) (*[]string, *int) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	replace, list, ensureCache, links := replaceLinkAgent, listManaged, ensureUVCache, ensureUVLinks
	t.Cleanup(func() {
		replaceLinkAgent, listManaged, ensureUVCache, ensureUVLinks = replace, list, ensureCache, links
	})
	var registered []string
	cacheCalls := 0
	replaceLinkAgent = func() (bool, error) { return replaced, nil }
	listManaged = func() ([]Info, error) { return infos, nil }
	ensureUVCache = func(...*hostinput.Reader) uvcache.State { cacheCalls++; return cache }
	ensureUVLinks = func(c Info, s uvcache.State) error {
		registered = append(registered, c.Name)
		if c.Name == fail {
			return errors.New("fixture listener check failed")
		}
		return nil
	}
	return &registered, &cacheCalls
}

func TestRefreshUVLinksRegistersRunningUVContainers(t *testing.T) {
	uv := map[string]string{uvcache.Label: "true"}
	infos := []Info{
		{Name: "uv-running", State: "running", Labels: uv},
		{Name: "uv-stopped", State: "exited", Labels: uv},
		{Name: "plain-running", State: "running", Labels: map[string]string{}},
		{Name: "uv-failing", State: "running", Labels: uv},
		{Name: "uv-second", State: "running", Labels: uv},
	}
	registered, cacheCalls := stubLinkRefresh(t, true, infos, uvcache.State{Active: true}, "uv-failing")
	var out bytes.Buffer
	RefreshUVLinks(&out)
	if got := strings.Join(*registered, ","); got != "uv-running,uv-failing,uv-second" {
		t.Fatalf("registered %q", got)
	}
	if *cacheCalls != 1 {
		t.Fatalf("cache prepared %d times", *cacheCalls)
	}
	if !strings.Contains(out.String(), "uv-failing: uv-link-unavailable: fixture listener check failed") || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("warnings %q", out.String())
	}
}

func TestRefreshUVLinksWithoutOutdatedAgentDoesNothing(t *testing.T) {
	infos := []Info{{Name: "uv-running", State: "running", Labels: map[string]string{uvcache.Label: "true"}}}
	registered, cacheCalls := stubLinkRefresh(t, false, infos, uvcache.State{Active: true}, "")
	listManaged = func() ([]Info, error) { t.Fatal("listed containers without a replaced agent"); return nil, nil }
	var out bytes.Buffer
	RefreshUVLinks(&out)
	if len(*registered) != 0 || *cacheCalls != 0 || out.Len() != 0 {
		t.Fatal(*registered, *cacheCalls, out.String())
	}
}

func TestRefreshUVLinksInactiveCacheSkipsRegistration(t *testing.T) {
	infos := []Info{{Name: "uv-running", State: "running", Labels: map[string]string{uvcache.Label: "true"}}}
	registered, _ := stubLinkRefresh(t, true, infos, uvcache.State{Reason: "fixture FUSE missing"}, "")
	var out bytes.Buffer
	RefreshUVLinks(&out)
	if len(*registered) != 0 || !strings.Contains(out.String(), "uv-cache-unavailable: fixture FUSE missing") {
		t.Fatal(*registered, out.String())
	}
}

func TestRefreshUVLinksReplaceFailureWarns(t *testing.T) {
	registered, _ := stubLinkRefresh(t, true, nil, uvcache.State{Active: true}, "")
	replaceLinkAgent = func() (bool, error) { return false, errors.New("fixture stop failed") }
	var out bytes.Buffer
	RefreshUVLinks(&out)
	if len(*registered) != 0 || !strings.Contains(out.String(), "uv-link-unavailable: fixture stop failed") {
		t.Fatal(*registered, out.String())
	}
}
