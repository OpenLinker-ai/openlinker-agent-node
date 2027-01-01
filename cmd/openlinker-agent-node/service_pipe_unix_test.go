//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServiceRunRejectsAPipeAsItsConfigurationWithoutBlocking(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the Agent Node binary")
	}
	binary := buildTransportFixture(t, "agent-node", ".")
	sandbox := newServiceSandbox(t, binary)
	dir := sandbox.host.ServiceDir("alpha")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "service.env"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	stdout, stderr, err := runServiceBinary(t, binary, sandbox.childEnv(), 10*time.Second, "service", "run", "--name", "alpha")
	if err == nil || stdout != "" || !strings.Contains(stderr, "not a regular file") {
		t.Fatalf("service run with a pipe as service.env: %v %q %q", err, stdout, stderr)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("service run waited %s on the pipe", elapsed)
	}
	for _, name := range []string{"status.json", "runtime"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("service run wrote %s although it had no configuration: %v", name, err)
		}
	}
}
