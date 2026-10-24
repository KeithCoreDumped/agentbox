package cli

import (
	"errors"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"io"
)

func cmdProxy(args []string, out, errout io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(errout, "usage: agentbox proxy status|check|restart|stop [--force]|logs [-f]")
		return 2
	}
	if err := container.CheckProxySupport(); err != nil {
		fmt.Fprintln(errout, "Agentbox:", err)
		return 95
	}
	var e error
	switch args[0] {
	case "status":
		if len(args) != 1 {
			return 2
		}
		e = container.ProxyStatus(out)
	case "check":
		if len(args) != 1 {
			return 2
		}
		e = container.ProxyCheck()
		if e == nil {
			fmt.Fprintln(out, "proxy configuration valid")
		}
	case "restart":
		if len(args) != 1 {
			return 2
		}
		e = container.ProxyRestart()
	case "stop":
		if len(args) > 2 || len(args) == 2 && args[1] != "--force" {
			return 2
		}
		e = container.ProxyStop(len(args) == 2)
	case "logs":
		if len(args) > 2 || len(args) == 2 && args[1] != "-f" {
			return 2
		}
		e = container.ProxyLogs(len(args) == 2, out, errout)
	default:
		fmt.Fprintln(errout, "unknown proxy command")
		return 2
	}
	if e != nil {
		fmt.Fprintln(errout, "Agentbox:", e)
		var configErr *container.ProxyConfigError
		if errors.As(e, &configErr) {
			return 95
		}
		return 92
	}
	return 0
}
