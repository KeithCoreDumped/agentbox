package netrelay

import "testing"

func TestPublishedAddr(t *testing.T) {
	ports := map[string][]portBinding{
		"80/tcp":   {{HostIP: "0.0.0.0", HostPort: "32768"}, {HostIP: "::", HostPort: "32768"}},
		"81/tcp":   {{HostIP: "::1", HostPort: "4000"}},
		"82/tcp":   {{HostIP: "192.168.1.5", HostPort: "4001"}},
		"83/tcp":   nil,
		"84/tcp":   {{HostIP: "127.0.0.1", HostPort: "4002"}},
		"8080/udp": {{HostIP: "0.0.0.0", HostPort: "4003"}},
	}
	for p, want := range map[uint32]string{80: "127.0.0.1:32768", 81: "[::1]:4000", 82: "", 83: "", 84: "127.0.0.1:4002", 8080: "", 9: ""} {
		got, ok, err := publishedAddr(ports, p)
		if err != nil || got != want || ok != (want != "") {
			t.Errorf("port %d: %q %v %v, want %q", p, got, ok, err, want)
		}
	}
}
