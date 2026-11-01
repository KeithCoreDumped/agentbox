package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/KeithCoreDumped/agentbox/internal/container"
)

const proxyUsage = "usage: agentbox proxy status|stop [--force]"

// cmdProxy keeps only status and stop; `config check|apply` validate and
// apply [proxy], and `agentbox logs --proxy` shows the sidecar logs.
func cmdProxy(args []string, out, errout io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(errout, proxyUsage)
		return 2
	}
	switch {
	case args[0] == "status" && len(args) == 1:
	case args[0] == "stop" && (len(args) == 1 || len(args) == 2 && args[1] == "--force"):
	default:
		fmt.Fprintln(errout, proxyUsage)
		return 2
	}
	if err := container.CheckProxySupport(); err != nil {
		fmt.Fprintln(errout, "Agentbox:", err)
		return 95
	}
	var e error
	if args[0] == "status" {
		e = container.ProxyStatus(out)
	} else {
		e = container.ProxyStop(len(args) == 2)
	}
	return proxyExit(e, errout)
}

func proxyExit(e error, errout io.Writer) int {
	if e == nil {
		return 0
	}
	fmt.Fprintln(errout, "Agentbox:", e)
	var configErr *container.ProxyConfigError
	if errors.As(e, &configErr) {
		return 95
	}
	return 92
}
