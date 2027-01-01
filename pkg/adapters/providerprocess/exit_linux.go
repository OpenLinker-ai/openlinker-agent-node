package providerprocess

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func awaitExit(process *os.Process) bool {
	for {
		if err := unix.Waitid(unix.P_PID, process.Pid, nil, unix.WEXITED|unix.WNOWAIT, nil); !errors.Is(err, unix.EINTR) {
			return err == nil
		}
	}
}
