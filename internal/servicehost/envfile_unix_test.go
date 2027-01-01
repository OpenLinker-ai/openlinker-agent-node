//go:build darwin || linux

package servicehost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func promptly(t *testing.T, label string, action func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- action() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s blocked", label)
		return nil
	}
}

func TestManagedEnvironmentFilesMustBeRegularFilesAndNeverBlock(t *testing.T) {
	for kind, replace := range map[string]func(t *testing.T, fixture *testHost, path string){
		"named pipe": func(t *testing.T, _ *testHost, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"symbolic link": func(t *testing.T, fixture *testHost, path string) {
			elsewhere := filepath.Join(fixture.root, "elsewhere.env")
			if err := os.WriteFile(elsewhere, []byte(testDataDirKey+"="+fixture.dataDir("elsewhere")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, path); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, _ *testHost, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"oversized file": func(t *testing.T, _ *testHost, path string) {
			if err := os.WriteFile(path, []byte("A="+strings.Repeat("x", maximumEnvironmentBytes)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(kind, func(t *testing.T) {
			fixture := newTestHost(t)
			installReady(t, fixture, "beta")
			if err := os.Remove(fixture.EnvPath("beta")); err != nil {
				t.Fatal(err)
			}
			replace(t, fixture, fixture.EnvPath("beta"))

			err := promptly(t, "service run on a "+kind, func() error {
				_, err := fixture.OpenRun("beta")
				return err
			})
			if err == nil || kind != "oversized file" && !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("service run read a %s as its configuration: %v", kind, err)
			}
			err = promptly(t, "install next to a "+kind, func() error {
				_, err := fixture.installAlpha(t, context.Background())
				return err
			})
			if err == nil || !strings.Contains(err.Error(), "beta") || errors.Is(err, ErrStartFailed) {
				t.Fatalf("an install compared against a %s: %v", kind, err)
			}
			mustNotExist(t, fixture.manager.UnitPath("alpha"))
			if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "beta"}); err != nil {
				t.Fatalf("the management lock or the instance was left unusable: %v", err)
			}
		})
	}
}

func TestInstallEnvFileDoesNotBlockOnNamedPipe(t *testing.T) {
	fixture := newTestHost(t)
	path := filepath.Join(fixture.root, "input.env")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	err := promptly(t, "install env file named pipe", func() error {
		_, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: path})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "env file") {
		t.Fatalf("named pipe env file error = %v", err)
	}
}

func TestInstallAcceptsARegularEnvFileSymlink(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	target := fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha"))
	alias := filepath.Join(fixture.root, "alias.env")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: alias}); err != nil {
		t.Fatal(err)
	}
}
