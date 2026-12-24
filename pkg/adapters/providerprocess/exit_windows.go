package providerprocess

import (
	"os"
	"syscall"
)

func awaitExit(process *os.Process) bool {
	exited := false
	err := process.WithHandle(func(handle uintptr) {
		event, err := syscall.WaitForSingleObject(syscall.Handle(handle), syscall.INFINITE)
		exited = err == nil && event == syscall.WAIT_OBJECT_0
	})
	return err == nil && exited
}
