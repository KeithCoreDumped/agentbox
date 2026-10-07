// Command protocol prints the Go source of truth for image builds.
package main

import (
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
)

func main() { fmt.Println(auxfiles.ProtocolVersion) }
