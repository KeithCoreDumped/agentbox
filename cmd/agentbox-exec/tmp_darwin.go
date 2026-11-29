package main

import (
	"fmt"
	"os"
)

func tmpMain(string) int {
	fmt.Fprintln(os.Stderr, "agentbox-exec: /tmp transfer requires Linux")
	return 1
}
