package providerprocess

import (
	"errors"

	"golang.org/x/sys/unix"
)

func PhysicalMemory() (uint64, error) {
	size, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, errors.Join(ErrUsageUnavailable, err)
	}
	return size, nil
}
