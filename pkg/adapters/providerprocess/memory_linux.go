package providerprocess

import (
	"errors"

	"golang.org/x/sys/unix"
)

func PhysicalMemory() (uint64, error) {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0, errors.Join(ErrUsageUnavailable, err)
	}
	return uint64(info.Totalram) * uint64(info.Unit), nil
}
