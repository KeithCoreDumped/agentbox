package proxy

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type Credential struct{ Endpoint, Value, Style, Env string }
type Registration struct{ Hash, Endpoint, Value, Style, CLI, Workspace, Container, ContainerID, ExecID, Digest string }
type Index struct {
	Container, ContainerID, ExecID, Digest string
	Hashes                                 []string
}
type Store struct{ Root string }

func NewStore(root string) *Store { return &Store{Root: root} }
func safeDir(path string) error {
	if e := os.MkdirAll(path, 0700); e != nil {
		return e
	}
	fi, e := os.Lstat(path)
	if e != nil {
		return e
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("unsafe gateway state directory")
	}
	return nil
}
func (s *Store) dirs(container string) error {
	if container != "" && !componentPattern.MatchString(container) {
		return fmt.Errorf("invalid gateway container name")
	}
	for _, p := range []string{s.Root, filepath.Join(s.Root, "gw"), filepath.Join(s.Root, "gw-index")} {
		if e := safeDir(p); e != nil {
			return e
		}
	}
	if container != "" {
		return safeDir(filepath.Join(s.Root, "gw-index", container))
	}
	return nil
}
func (s *Store) index(container, id string) string {
	return filepath.Join(s.Root, "gw-index", container, id+".json")
}
func (s *Store) SessionLock(container, id string) (func() error, error) {
	if !componentPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid gateway exec ID")
	}
	if e := s.dirs(container); e != nil {
		return nil, e
	}
	path := filepath.Join(s.Root, "gw-index", container, id+".lock")
	if fi, e := os.Lstat(path); e == nil && !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("unsafe gateway session lock")
	}
	return fslock.Lock(path)
}
func Endpoint(raw string) (*url.URL, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("invalid gateway endpoint")
	}
	return u, nil
}
func (s *Store) Register(idx Index, cli, workspace string, credentials []Credential) (map[string]string, error) {
	if !componentPattern.MatchString(idx.ExecID) || !componentPattern.MatchString(idx.Container) || !digestPattern.MatchString(idx.Digest) {
		return nil, fmt.Errorf("invalid gateway registration identity")
	}
	if e := s.dirs(idx.Container); e != nil {
		return nil, e
	}
	held, e := fslock.Held(filepath.Join(s.Root, "gw-index", idx.Container, idx.ExecID+".lock"))
	if e != nil || !held {
		return nil, fmt.Errorf("gateway session lock is not held")
	}
	values := map[string]string{}
	var records []Registration
	for _, c := range credentials {
		if _, e := Endpoint(c.Endpoint); e != nil {
			return nil, e
		}
		if c.Value == "" || c.Style != "bearer" && c.Style != "api-key" {
			return nil, fmt.Errorf("invalid gateway credential")
		}
		b := make([]byte, 16)
		if _, e = rand.Read(b); e != nil {
			return nil, e
		}
		token := "agentbox-" + hex.EncodeToString(b)
		hash := Hash([]byte(token))
		idx.Hashes = append(idx.Hashes, hash)
		values[c.Env] = token
		records = append(records, Registration{Hash: hash, Endpoint: c.Endpoint, Value: c.Value, Style: c.Style, CLI: cli, Workspace: workspace, Container: idx.Container, ContainerID: idx.ContainerID, ExecID: idx.ExecID, Digest: idx.Digest})
	}
	// Publish the host-only revocation index before any usable registration.
	if e = WriteJSON(s.index(idx.Container, idx.ExecID), idx); e != nil {
		return nil, e
	}
	for _, r := range records {
		if e = WriteJSON(filepath.Join(s.Root, "gw", r.Hash+".json"), r); e != nil {
			s.Revoke(idx.Container, idx.ExecID)
			return nil, e
		}
	}
	return values, nil
}
func (s *Store) Revoke(container, id string) {
	if !componentPattern.MatchString(container) || !componentPattern.MatchString(id) {
		return
	}
	var idx Index
	if ReadJSON(s.index(container, id), &idx) == nil {
		for _, hash := range idx.Hashes {
			if digestPattern.MatchString(hash) {
				_ = os.Remove(filepath.Join(s.Root, "gw", hash+".json"))
			}
		}
	}
	_ = os.Remove(s.index(container, id))
	// The exec ID is unique, so removing a still-held lock cannot let a
	// second session share it; Lookup then fails closed on the missing file.
	_ = os.Remove(filepath.Join(s.Root, "gw-index", container, id+".lock"))
}
func (s *Store) Lookup(token, digest string, running func(string) (bool, error)) (*Registration, error) {
	hash := Hash([]byte(token))
	var r Registration
	if e := ReadJSON(filepath.Join(s.Root, "gw", hash+".json"), &r); e != nil {
		return nil, e
	}
	if r.Hash != hash || r.Digest != digest || !componentPattern.MatchString(r.Container) || !componentPattern.MatchString(r.ExecID) {
		return nil, fmt.Errorf("invalid gateway registration")
	}
	var idx Index
	if e := ReadJSON(s.index(r.Container, r.ExecID), &idx); e != nil {
		return nil, e
	}
	if idx.Container != r.Container || idx.ContainerID != r.ContainerID || idx.ExecID != r.ExecID || idx.Digest != r.Digest {
		return nil, fmt.Errorf("invalid gateway index")
	}
	found := false
	for _, h := range idx.Hashes {
		if h == hash {
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("registration is not indexed")
	}
	held, e := fslock.Held(filepath.Join(s.Root, "gw-index", r.Container, r.ExecID+".lock"))
	if e != nil || !held {
		return nil, fmt.Errorf("gateway session ended")
	}
	ok, e := running(r.ContainerID)
	if e != nil || !ok {
		return nil, fmt.Errorf("gateway container stopped or unavailable")
	}
	return &r, nil
}
func (s *Store) Sweep(digest string, running func(string) (bool, error)) {
	root := filepath.Join(s.Root, "gw-index")
	entries, _ := os.ReadDir(root)
	for _, dir := range entries {
		if !dir.IsDir() || !componentPattern.MatchString(dir.Name()) {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(root, dir.Name()))
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			id := strings.TrimSuffix(f.Name(), ".json")
			var idx Index
			e := ReadJSON(s.index(dir.Name(), id), &idx)
			held, he := fslock.Held(filepath.Join(root, dir.Name(), id+".lock"))
			alive, ae := running(idx.ContainerID)
			if e != nil || he != nil || ae != nil || !held || !alive || idx.Digest != digest {
				s.Revoke(dir.Name(), id)
			}
		}
	}
	// Remove unindexed registrations, including interrupted publications.
	regs, _ := os.ReadDir(filepath.Join(s.Root, "gw"))
	for _, f := range regs {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		var r Registration
		if ReadJSON(filepath.Join(s.Root, "gw", f.Name()), &r) != nil {
			_ = os.Remove(filepath.Join(s.Root, "gw", f.Name()))
			continue
		}
		var idx Index
		if ReadJSON(s.index(r.Container, r.ExecID), &idx) != nil {
			_ = os.Remove(filepath.Join(s.Root, "gw", f.Name()))
		}
	}
}
func (s *Store) Clear() {
	for _, name := range []string{"gw", "gw-index"} {
		path := filepath.Join(s.Root, name)
		fi, e := os.Lstat(path)
		if e == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
			_ = os.RemoveAll(path)
		}
	}
}
func (s *Store) Count() int {
	entries, _ := os.ReadDir(filepath.Join(s.Root, "gw"))
	n := 0
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			n++
		}
	}
	return n
}

// Gateway validates host-only locks and container state on each request. Its
// digest stays fixed: version changes stop the keeper before replacing active.
func GatewayHandler(s *Store, digest string, transport http.RoundTripper, running func(string) (bool, error), logStatus func(string, int)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.IsAbs() || r.Method == http.MethodConnect {
			http.Error(w, "unauthorized", 401)
			return
		}
		token := r.Header.Get("x-api-key")
		if token == "" {
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "Bearer ") {
				http.Error(w, "unauthorized", 401)
				return
			}
			token = strings.TrimPrefix(auth, "Bearer ")
		}
		reg, e := s.Lookup(token, digest, running)
		if e != nil {
			http.Error(w, "unauthorized", 401)
			return
		}
		base, e := Endpoint(reg.Endpoint)
		if e != nil {
			http.Error(w, "unauthorized", 401)
			return
		}
		p := httputil.NewSingleHostReverseProxy(base)
		p.Transport = transport
		p.FlushInterval = -1
		director := p.Director
		p.Director = func(req *http.Request) {
			director(req)
			req.Host = base.Host
			for _, header := range []string{"Authorization", "Proxy-Authorization", "X-Api-Key", "Api-Key", "X-Auth-Token", "X-Goog-Api-Key", "Cookie"} {
				req.Header.Del(header)
			}
			if reg.Style == "api-key" {
				req.Header.Set("x-api-key", reg.Value)
			} else {
				req.Header.Set("Authorization", "Bearer "+reg.Value)
			}
		}
		p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, e error) {
			logStatus(reg.ExecID, 502)
			http.Error(w, "upstream failed", 502)
		}
		p.ModifyResponse = func(resp *http.Response) error { logStatus(reg.ExecID, resp.StatusCode); return nil }
		p.ServeHTTP(w, r)
	})
}
