package sessionsandbox

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func identifyFile(parent *os.Root, name string, info *syscall.Stat_t) fileIdentity {
	id := fileIdentity{device: uint64(info.Dev), inode: info.Ino}
	directory, err := parent.Open(".")
	if err != nil {
		return id
	}
	defer directory.Close()
	fd := int(directory.Fd())
	var stat unix.Statx_t
	if unix.Statx(fd, name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &stat) == nil && stat.Mask&unix.STATX_BTIME != 0 {
		id.born = stat.Btime.Sec*1_000_000_000 + int64(stat.Btime.Nsec)
	}
	if handle, _, err := unix.NameToHandleAt(fd, name, 0); err == nil {
		id.handleType = handle.Type()
		id.handle = string(handle.Bytes())
	}
	return id
}

func changeTime(stat *syscall.Stat_t) int64 { return stat.Ctim.Nano() }

func countsFreeFiles(stat unix.Statfs_t) bool { return stat.Files > 0 }
