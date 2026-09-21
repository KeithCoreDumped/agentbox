// Package session runs a managed CLI inside its container via docker exec:
// env whitelist forwarding, byte-level stdio passthrough, exit-code
// handling, and cancellation. See docs/design/03-session-execution.md.
package session

// TODO(dev-order 3,5): docker exec -i -w <cwd> -e AGENTBOX_EXEC_ID ...
// <container> /usr/local/bin/agentbox-exec -- <real cli> <args...>;
// exec-id flock; signal-triggered reverse kill; host-side reaper;
// exit-code disambiguation (125/126/127 docker vs CLI, 90-99 agentbox).
