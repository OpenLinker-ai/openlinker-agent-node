//go:build darwin || linux

package servicehost

import (
	"errors"
	"syscall"
)

const openNoFollow = syscall.O_NOFOLLOW

func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
