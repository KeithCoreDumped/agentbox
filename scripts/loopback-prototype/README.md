# Loopback stdio tunnel: stage 0 only

Independent standard-library Go prototype; does not change the production helper,
reaper, environment filtering, or helper protocol version.

Build this directory for the host and the container's OS/architecture. Create a
uniquely named isolated Docker container with `--network none --user 65534:65534`,
copy its Linux executable to `/tmp/prototype`, then run:

```
prototype host CONTAINER 30m
```

The host launches `docker exec -i CONTAINER /tmp/prototype guest`. Only the
**test fixture** opens a host loopback listener; the tunnel opens none. Guest
listeners bind IPv4 loopback at a random port. The host validates OPEN against
that port and its fixed loopback target. Frames have a 9-byte header, stream IDs,
256 KiB initial per-stream credit, 32 KiB maximum payload, and TCP half-close.

Output first measures the direct host fixture, then the container path:
100 MiB deterministic content (every byte checked), 50 concurrent CONNECT/GETs,
100 sequential CONNECT handshakes, and simultaneous SSE plus idle CONNECT for
the requested duration. SSE sequence numbers and the post-idle response are
checked. A single run does not measure a completely idle stdio link because SSE
continues to send frames. CONNECT uses a controlled fixture, not TLS or an
external proxy/API. Timing differences include platform scheduling and client
execution differences; they are not pure frame protocol overhead.

`go test -race ./...` checks concurrent requests larger than the credit window
and request half-close followed by a response. It uses 8 concurrent large
requests: an initial 50-large-request run on macOS hit kernel socket buffer
exhaustion. The separate three-platform benchmark uses 50 small requests.

This is not a production protocol implementation: no control socket, persistent
registry, reconnect, IPv6 listener, metrics/log rotation, full malformed-peer
validation, or library comparison. Run-directory cleanup and remote executable
cleanup remain the operator's responsibility. Do not run against managed
workspace containers.
