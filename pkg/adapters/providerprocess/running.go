package providerprocess

import (
	"errors"
	"io/fs"
	"syscall"
)

type runningProcess struct {
	pid        int
	parent     int
	birth      uint64
	unreadable bool
}

type processKey struct {
	pid   int
	birth uint64
}

func (process runningProcess) key() processKey {
	return processKey{pid: process.pid, birth: process.birth}
}

func processEnded(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}
