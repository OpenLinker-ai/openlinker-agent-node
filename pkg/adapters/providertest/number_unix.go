//go:build darwin || linux

package providertest

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func ReuseClientNumber(t *testing.T, command *exec.Cmd) (intact func() bool) {
	t.Helper()
	other := exec.Command("/bin/sleep", "60")
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = other.Wait()
	}()
	t.Cleanup(func() {
		_ = other.Process.Kill()
		<-ended
	})
	number, end := other.Process.Pid, command.Cancel
	command.Cancel = func() error {
		if syscall.Kill(command.Process.Pid, 0) != nil {
			command.Process.Pid = number
		}
		return end()
	}
	return func() bool {
		select {
		case <-ended:
			return false
		case <-time.After(200 * time.Millisecond):
			return true
		}
	}
}
