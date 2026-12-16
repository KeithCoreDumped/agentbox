package main

import (
	"fmt"
	"os"
)

func sshdStdio() int {
	fmt.Fprintln(os.Stderr, "agentbox-exec: --sshd-stdio requires Linux")
	return 90
}

func sshdSession([]string) int {
	fmt.Fprintln(os.Stderr, "agentbox-exec: --sshd-session requires Linux")
	return 90
}
