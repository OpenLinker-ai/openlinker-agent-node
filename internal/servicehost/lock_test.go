package servicehost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
)

func TestServiceManagementIsRefusedWhileAnotherCommandHoldsTheLock(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	before, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	calls := len(fixture.manager.recorded())
	held, err := appfiles.AcquireLock(filepath.Join(fixture.servicesRoot(), managementLockName))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, installErr := fixture.Install(ctx, InstallOptions{Name: "beta", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("beta"))})
	_, uninstallErr := fixture.Uninstall(ctx, UninstallOptions{Name: "alpha", PurgeEnv: true})
	for label, err := range map[string]error{"install": installErr, "uninstall": uninstallErr, "restart": fixture.Restart(ctx, "alpha")} {
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("%s while another command holds the lock = %v", label, err)
		}
	}
	if len(fixture.manager.recorded()) != calls {
		t.Fatalf("a refused command reached the service manager: %v", fixture.manager.recorded()[calls:])
	}
	mustNotExist(t, fixture.ServiceDir("beta"))
	mustExist(t, fixture.manager.UnitPath("alpha"))
	after, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("a refused command changed service.env")
	}
	if _, err := fixture.Status(ctx, "alpha"); err != nil {
		t.Fatalf("status needs no management lock: %v", err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	if err := fixture.Restart(ctx, "alpha"); err != nil {
		t.Fatalf("restart after the lock was released: %v", err)
	}
}

func TestConcurrentInstallsOfOneNameLeaveExactlyOneIntactService(t *testing.T) {
	fixture := newTestHost(t)
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	fixture.manager.onStart = func(name string) {
		once.Do(func() { close(entered) })
		<-proceed
		run, err := fixture.OpenRun(name)
		if err != nil {
			panic(err)
		}
		run.Report(PhaseLocked, ReasonNone)
		run.Report(PhaseReady, ReasonNone)
	}
	first := fixture.envFile(t, "OWNER=first", testDataDirKey+"="+fixture.dataDir("first"))
	second := filepath.Join(fixture.root, "second.env")
	if err := os.WriteFile(second, []byte("OWNER=second\n"+testDataDirKey+"="+fixture.dataDir("second")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: first})
		firstDone <- err
	}()
	<-entered
	_, secondErr := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: second})
	if !errors.Is(secondErr, ErrBusy) {
		t.Fatalf("a second install during the first = %v", secondErr)
	}
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("an uninstall during an install = %v", err)
	}
	close(proceed)
	if err := <-firstDone; err != nil {
		t.Fatalf("the first install lost to a refused one: %v", err)
	}
	want, _ := os.ReadFile(first)
	got, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil || !bytes.Equal(want, got) {
		t.Fatal("the refused install overwrote the configuration of the winner")
	}
	mustExist(t, fixture.manager.UnitPath("alpha"))
	if fixture.manager.count("start alpha") != 1 || fixture.manager.count("stop") != 0 {
		t.Fatalf("manager calls = %v", fixture.manager.recorded())
	}
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"}); err != nil {
		t.Fatalf("the lock was not released after the install: %v", err)
	}
}

func TestTheManagementLockIsReleasedAfterAFailedInstall(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseExited)
	if _, err := fixture.installAlpha(t, context.Background()); !errors.Is(err, ErrStartFailed) {
		t.Fatal(err)
	}
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	if _, err := fixture.installAlpha(t, context.Background()); err != nil {
		t.Fatalf("install after a failed install: %v", err)
	}
}
