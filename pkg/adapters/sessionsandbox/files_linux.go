package sessionsandbox

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func birthTime(parent *os.Root, name string, _ *syscall.Stat_t) int64 {
	directory, err := parent.Open(".")
	if err != nil {
		return 0
	}
	defer directory.Close()
	var stat unix.Statx_t
	if unix.Statx(int(directory.Fd()), name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &stat) != nil || stat.Mask&unix.STATX_BTIME == 0 {
		return 0
	}
	return stat.Btime.Sec*1_000_000_000 + int64(stat.Btime.Nsec)
}

func changeTime(stat *syscall.Stat_t) int64 { return stat.Ctim.Nano() }

func countsFreeFiles(stat unix.Statfs_t) bool { return stat.Files > 0 }
