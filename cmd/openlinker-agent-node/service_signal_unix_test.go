//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServiceRunKeepsASignalThatArrivesDuringStartup(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the Agent Node binary")
	}
	binary := buildTransportFixture(t, "agent-node", ".")
	sandbox := newServiceSandbox(t, binary)
	core := newServiceTestCore(t)
	backend := newServiceBackend(t)
	dataDir := filepath.Join(sandbox.home, "runtime", "early-signal")
	dir := sandbox.host.ServiceDir("alpha")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(dir, "service.env")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "service", "run", "--name", "alpha")
	command.Env = sandbox.childEnv()
	var stderr strings.Builder
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	t.Cleanup(func() { _ = command.Process.Kill() })

	var writer *os.File
	serviceEventually(t, 15*time.Second, "service run to read its configuration", func() bool {
		descriptor, err := syscall.Open(pipe, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return false
		}
		writer = os.NewFile(uintptr(descriptor), pipe)
		return true
	})
	if err := command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	lines := strings.Join(sandbox.httpEnvironment(core, backend, dataDir), "\n") + "\n"
	if _, err := writer.WriteString(lines); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a stop request during startup ended with %v\n%s", err, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the stop request that arrived during startup was lost; the Node kept serving (%d sessions)\n%s",
			len(core.snapshot().hellos), stderr.String())
	}
	if hellos := len(core.snapshot().hellos); hellos != 0 {
		t.Fatalf("a Node that was told to stop during startup opened %d sessions", hellos)
	}
	if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a Node that was told to stop during startup opened the data directory: %v", err)
	}
}
