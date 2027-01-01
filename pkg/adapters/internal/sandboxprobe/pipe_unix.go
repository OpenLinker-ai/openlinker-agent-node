//go:build darwin || linux

package sandboxprobe

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

type Pipe struct{ descriptor int }

func OpenPipe(path string) *Pipe {
	if unix.Mkfifo(path, 0o600) != nil {
		return nil
	}
	descriptor, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = os.Remove(path)
		return nil
	}
	return &Pipe{descriptor: descriptor}
}

func (pipe *Pipe) Held(limit time.Duration) bool {
	for deadline := time.Now().Add(limit); ; time.Sleep(20 * time.Millisecond) {
		if count, err := unix.Read(pipe.descriptor, make([]byte, 1)); count == 0 && err == nil {
			return false
		}
		if time.Now().After(deadline) {
			return true
		}
	}
}

func (pipe *Pipe) Close() { _ = unix.Close(pipe.descriptor) }
