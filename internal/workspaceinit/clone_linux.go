//go:build linux

package workspaceinit

import (
	"os"
	"syscall"
)

const ioctlFICLONE = 0x40049409

func tryReflink(dst, src *os.File) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, dst.Fd(), ioctlFICLONE, src.Fd())
	if errno != 0 {
		return errno
	}
	return nil
}
