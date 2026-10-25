package pkgcfg

import (
	"errors"
	"os"
)

func readGenerated(root *os.Root, name string) ([]byte, error) {
	return nil, errors.New("generated configuration is only supported on Linux")
}
