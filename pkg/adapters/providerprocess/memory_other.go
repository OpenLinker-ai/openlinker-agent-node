//go:build !darwin && !linux

package providerprocess

func PhysicalMemory() (uint64, error) {
	return 0, ErrUsageUnavailable
}
