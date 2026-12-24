package sessionsandbox

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func birthTime(_ *os.Root, _ string, stat *syscall.Stat_t) int64 { return stat.Birthtimespec.Nano() }

func changeTime(stat *syscall.Stat_t) int64 { return stat.Ctimespec.Nano() }

func countsFreeFiles(stat unix.Statfs_t) bool { return stat.Ffree > 0 }
