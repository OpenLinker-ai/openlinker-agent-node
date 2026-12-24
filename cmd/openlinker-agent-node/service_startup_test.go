package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/internal/servicehost"
)

func TestServiceRunRegistersSignalsBeforeStartupWorkAndStopsOnAnEarlyOne(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	sandbox := newServiceSandbox(t, filepath.Join(t.TempDir(), "binary-must-not-run"))
	core := newServiceTestCore(t)
	backend := newServiceBackend(t)
	dataDir := filepath.Join(sandbox.home, "runtime", "early-signal")
	dir := sandbox.host.ServiceDir("alpha")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join(sandbox.httpEnvironment(core, backend, dataDir), "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "service.env"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	before := os.Environ()
	sort.Strings(before)
	t.Cleanup(func() {
		os.Clearenv()
		for _, entry := range before {
			name, value, _ := strings.Cut(entry, "=")
			_ = os.Setenv(name, value)
		}
	})

	var order []string
	var registered chan os.Signal
	entered, barrier := make(chan struct{}), make(chan struct{})
	startup := serviceStartup{
		signals: func() (chan os.Signal, func()) {
			order = append(order, "signals registered")
			registered = make(chan os.Signal, 2)
			return registered, func() {}
		},
		openHost: func() (*servicehost.Host, error) {
			order = append(order, "startup work")
			close(entered)
			<-barrier
			return sandbox.host, nil
		},
	}
	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- startup.run("alpha", &stderr) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("service run never reached its startup work")
	}
	if strings.Join(order, ",") != "signals registered,startup work" {
		t.Fatalf("startup order = %v; a stop request during startup work would be lost", order)
	}
	registered <- syscall.SIGTERM
	close(barrier)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a stop request during startup ended with %v\n%s", err, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the stop request that arrived during startup was lost\n%s", stderr.String())
	}
	if core.discoveryRequests.Load() != 0 || len(core.snapshot().hellos) != 0 {
		t.Fatal("a Node that was told to stop during startup contacted the platform")
	}
	if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a Node that was told to stop during startup opened the data directory: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "status.json"))
	if err != nil || !strings.Contains(string(raw), `"reason": "stopped"`) {
		t.Fatalf("status after an early stop = %s %v", raw, err)
	}
	after := os.Environ()
	sort.Strings(after)
	if strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatal("a Node that was told to stop during startup still replaced its environment")
	}
}
