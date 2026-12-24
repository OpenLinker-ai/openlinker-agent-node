package sessionsandbox

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func clearProtectionInside(directory *os.Root, name string) {
	opened, err := directory.Open(".")
	if err != nil {
		return
	}
	defer opened.Close()
	_ = unix.Lremovexattr("/proc/self/fd/"+strconv.Itoa(int(opened.Fd()))+"/"+name, "system.posix_acl_default")
}
