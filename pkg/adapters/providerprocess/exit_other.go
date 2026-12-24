//go:build !darwin && !linux && !windows

package providerprocess

import "os"

func awaitExit(*os.Process) bool { return false }
