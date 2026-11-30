//go:build !linux

package workspaceinit

import (
	"os"
	"syscall"
)

func tryReflink(_, _ *os.File) error {
	return syscall.EOPNOTSUPP
}
