//go:build unix

package agentsandbox

import (
	"fmt"
	"os"
	"syscall"
)

func inode(info os.FileInfo) string {
	if status, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", status.Dev, status.Ino)
	}
	return ""
}
