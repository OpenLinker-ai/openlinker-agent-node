package providerprocess

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func awaitExit(process *os.Process) bool {
	queue, err := unix.Kqueue()
	if err != nil {
		return false
	}
	defer unix.Close(queue)
	exit := []unix.Kevent_t{{Ident: uint64(process.Pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}}
	seen := make([]unix.Kevent_t, 1)
	for {
		count, err := unix.Kevent(queue, exit, seen, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil && count == 1 && seen[0].Flags&unix.EV_ERROR != 0 {
			err = unix.Errno(seen[0].Data)
		}
		return err == nil && count == 1 || errors.Is(err, unix.ESRCH)
	}
}
