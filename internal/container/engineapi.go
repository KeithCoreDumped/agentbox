package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/platform"
)

// Minimal Docker Engine API client for what the docker CLI cannot do:
// `docker network connect` has no MAC address option. Only a local unix
// socket endpoint is supported, and requests use the API version the daemon
// reports: a request with an older version can return 200 and silently
// ignore EndpointConfig.MacAddress, so callers read the result back.

// errEngineEndpoint marks a Docker endpoint the client does not support.
var errEngineEndpoint = errors.New("only a local unix socket Docker endpoint is supported")

// minMACConnectAPI is the lowest request API version measured to apply
// EndpointConfig.MacAddress on network connect: Docker 29.8 (API 1.56)
// returns 200 but ignores the MAC for requests at 1.53 and below. Daemons
// reporting an older API version fall back to replacing the container.
var minMACConnectAPI = apiVersion{1, 54}

type apiVersion struct{ major, minor int }

func parseAPIVersion(s string) (apiVersion, error) {
	maj, min, ok := strings.Cut(s, ".")
	a, err1 := strconv.Atoi(maj)
	b, err2 := strconv.Atoi(min)
	if !ok || err1 != nil || err2 != nil || a < 1 || b < 0 {
		return apiVersion{}, fmt.Errorf("invalid Docker API version %q", s)
	}
	return apiVersion{a, b}, nil
}

func (v apiVersion) less(o apiVersion) bool {
	return v.major < o.major || v.major == o.major && v.minor < o.minor
}

func (v apiVersion) String() string { return fmt.Sprintf("%d.%d", v.major, v.minor) }

// engineClient talks to the daemon over its unix socket.
type engineClient struct {
	http    *http.Client
	version apiVersion
}

// dockerEndpoint resolves the endpoint of dockerBin; tests replace it.
var dockerEndpoint = func() (string, error) { return platform.DockerEndpoint(dockerBin) }

// newEngineClient resolves the endpoint and the daemon API version. It fails
// with errEngineEndpoint for tcp://, ssh:// and other non-unix endpoints.
var newEngineClient = func() (*engineClient, error) {
	endpoint, err := dockerEndpoint()
	if err != nil {
		return nil, err
	}
	socket, ok := strings.CutPrefix(endpoint, "unix://")
	if !ok || !strings.HasPrefix(socket, "/") {
		return nil, fmt.Errorf("%w (endpoint %s)", errEngineEndpoint, endpoint)
	}
	c := &engineClient{http: &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}}
	var v struct{ ApiVersion string }
	if err := c.do(http.MethodGet, "/version", nil, &v); err != nil {
		return nil, fmt.Errorf("Docker API version: %w", err)
	}
	if c.version, err = parseAPIVersion(v.ApiVersion); err != nil {
		return nil, err
	}
	return c, nil
}

// do sends one request. The path is versioned with c.version once known.
func (c *engineClient) do(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	if c.version != (apiVersion{}) {
		path = "/v" + c.version.String() + path
	}
	req, err := http.NewRequest(method, "http://docker"+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var e struct{ Message string }
		if json.Unmarshal(data, &e) == nil && e.Message != "" {
			return fmt.Errorf("docker: %s", e.Message)
		}
		return fmt.Errorf("docker: %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// supportsMACConnect reports whether network connect applies a MAC address.
func (c *engineClient) supportsMACConnect() bool { return !c.version.less(minMACConnectAPI) }

// connectNetwork attaches container to network; mac "" lets Docker assign
// the address.
func (c *engineClient) connectNetwork(network, container, mac string) error {
	type endpointConfig struct {
		MacAddress string `json:",omitempty"`
	}
	body := struct {
		Container      string
		EndpointConfig endpointConfig
	}{container, endpointConfig{mac}}
	return c.do(http.MethodPost, "/networks/"+url.PathEscape(network)+"/connect", body, nil)
}
