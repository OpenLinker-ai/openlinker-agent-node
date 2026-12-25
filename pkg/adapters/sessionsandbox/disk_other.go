//go:build !darwin && !linux

package sessionsandbox

import (
	"context"
	"os"
)

func measureSession(context.Context, uint64, *os.Root, *os.Root) (diskUsage, error) {
	return diskUsage{}, ErrUsageUnmeasured
}

func smallestFreeSpace(...string) (uint64, error) { return 0, ErrUsageUnmeasured }

func clearProtectionInside(*os.Root, string) {}
