package servicehost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedDataDir(t *testing.T, fixture *testHost, name string) string {
	t.Helper()
	dir := fixture.dataDir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dir, "identity-sentinel")
	if err := os.WriteFile(sentinel, []byte("worker identity"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sentinel
}

func assertDataDirUntouched(t *testing.T, sentinel string) {
	t.Helper()
	raw, err := os.ReadFile(sentinel)
	if err != nil || string(raw) != "worker identity" {
		t.Fatalf("the data directory was changed: %v", err)
	}
	if entries := leftovers(t, filepath.Dir(sentinel)); len(entries) != 1 {
		t.Fatalf("the data directory gained or lost entries: %v", entries)
	}
}

func TestUninstallKeepsEnvAndDataDirByDefault(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	sentinel := seedDataDir(t, fixture, "alpha")
	report, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if !report.UnitRemoved || report.EnvRemoved || report.EnvPath != fixture.EnvPath("alpha") {
		t.Fatalf("report = %#v", report)
	}
	mustNotExist(t, fixture.manager.UnitPath("alpha"))
	if fixture.manager.count("stop alpha") != 1 || fixture.manager.count("removed alpha") != 1 {
		t.Fatalf("manager calls = %v", fixture.manager.recorded())
	}
	if info := mustExist(t, fixture.EnvPath("alpha")); info.Mode().Perm() != 0o600 {
		t.Fatalf("retained service.env mode = %v", info.Mode())
	}
	assertDataDirUntouched(t, sentinel)
}

func TestUninstallPurgeEnvRemovesOnlyServiceFiles(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	installReady(t, fixture, "beta")
	sentinel := seedDataDir(t, fixture, "alpha")
	report, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha", PurgeEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.UnitRemoved || !report.EnvRemoved {
		t.Fatalf("report = %#v", report)
	}
	mustNotExist(t, fixture.manager.UnitPath("alpha"))
	mustNotExist(t, fixture.ServiceDir("alpha"))
	mustExist(t, fixture.EnvPath("beta"))
	mustExist(t, fixture.manager.UnitPath("beta"))
	assertDataDirUntouched(t, sentinel)
}

func TestUninstallPurgeEnvAfterDefaultUninstall(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	sentinel := seedDataDir(t, fixture, "alpha")
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	again, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"})
	if err != nil || again.UnitRemoved || again.EnvRemoved {
		t.Fatalf("repeated default uninstall = %#v, %v", again, err)
	}
	mustExist(t, fixture.EnvPath("alpha"))
	report, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha", PurgeEnv: true})
	if err != nil || report.UnitRemoved || !report.EnvRemoved {
		t.Fatalf("purge after uninstall = %#v, %v", report, err)
	}
	mustNotExist(t, fixture.ServiceDir("alpha"))
	assertDataDirUntouched(t, sentinel)
}

func TestUninstallUnknownName(t *testing.T) {
	fixture := newTestHost(t)
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "ghost"}); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("unknown uninstall = %v", err)
	}
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "Bad/Name"}); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("invalid uninstall name = %v", err)
	}
	if len(fixture.manager.recorded()) != 0 {
		t.Fatalf("manager calls = %v", fixture.manager.recorded())
	}
}

func TestUninstallKeepsUnitWhenStopIsNotConfirmed(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	fixture.manager.stopKeeps = true
	_, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha", PurgeEnv: true})
	if !errors.Is(err, ErrStopUnconfirmed) {
		t.Fatalf("unconfirmed stop = %v", err)
	}
	mustExist(t, fixture.manager.UnitPath("alpha"))
	mustExist(t, fixture.EnvPath("alpha"))
	if fixture.manager.count("removed") != 0 {
		t.Fatal("the unit was removed before it was confirmed stopped")
	}
}

func TestRestartRequiresInstalledUnit(t *testing.T) {
	fixture := newTestHost(t)
	if err := fixture.Restart(context.Background(), "alpha"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("restart of a missing service = %v", err)
	}
	installReady(t, fixture, "alpha")
	if err := fixture.Restart(context.Background(), "alpha"); err != nil {
		t.Fatal(err)
	}
	if fixture.manager.count("restart alpha") != 1 {
		t.Fatalf("manager calls = %v", fixture.manager.recorded())
	}
	fixture.manager.restartErr = errors.New("kickstart failed")
	if err := fixture.Restart(context.Background(), "alpha"); err == nil || !strings.Contains(err.Error(), "kickstart failed") {
		t.Fatalf("restart error = %v", err)
	}
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.Restart(context.Background(), "alpha"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("restart after uninstall = %v", err)
	}
}

func TestStatusReportsUnitProcessPlatformExitAndLog(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	ctx := context.Background()
	status, err := fixture.Status(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if !status.Installed || !status.Active || status.State != "running" || status.PID != os.Getpid() || !status.Connected ||
		status.Phase != string(PhaseReady) || status.LogLocation != "fake-log alpha" ||
		status.UnitPath != fixture.manager.UnitPath("alpha") || status.EnvPath != fixture.EnvPath("alpha") || !status.EnvPresent {
		t.Fatalf("ready status = %#v", status)
	}
	if status.Note != SerialAdmissionNote || !strings.Contains(status.Note, "login") || !strings.Contains(status.Note, "one Run at a time") {
		t.Fatalf("status does not explain the serial rule: %q", status.Note)
	}
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"name":"alpha"`, `"installed":true`, `"active":true`, `"connected":true`, `"pid":`, `"log_location":"fake-log alpha"`, `"note":"`} {
		if !strings.Contains(string(encoded), field) {
			t.Fatalf("JSON status lacks %s: %s", field, encoded)
		}
	}

	fixture.manager.mu.Lock()
	fixture.manager.pid["alpha"] = os.Getpid() + 1
	fixture.manager.mu.Unlock()
	if status, err = fixture.Status(ctx, "alpha"); err != nil || status.Connected {
		t.Fatalf("a restarted process inherited the previous connection: %#v %v", status, err)
	}

	run, err := fixture.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	run.Report(PhaseLocked, ReasonNone)
	fixture.manager.mu.Lock()
	fixture.manager.pid["alpha"] = os.Getpid()
	fixture.manager.mu.Unlock()
	if status, err = fixture.Status(ctx, "alpha"); err != nil || status.Connected || status.Phase != string(PhaseLocked) {
		t.Fatalf("locked status = %#v %v", status, err)
	}

	run.Report(PhaseExited, ReasonDataDirInUse)
	fixture.manager.mu.Lock()
	fixture.manager.active["alpha"], fixture.manager.pid["alpha"] = false, 0
	fixture.manager.lastExit["alpha"] = "exit code 1"
	fixture.manager.mu.Unlock()
	status, err = fixture.Status(ctx, "alpha")
	if err != nil || status.Active || status.Connected || status.PID != 0 || status.State != "stopped" ||
		status.LastExit != "exit code 1" || status.LastExitReason != ReasonDataDirInUse.Description() {
		t.Fatalf("exited status = %#v %v", status, err)
	}
}

func TestStatusOfRetainedAndUnknownInstances(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "beta")
	installReady(t, fixture, "alpha")
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "beta"}); err != nil {
		t.Fatal(err)
	}
	status, err := fixture.Status(context.Background(), "beta")
	if err != nil || status.Installed || status.Active || status.Connected || !status.EnvPresent || status.State != "not installed" {
		t.Fatalf("retained status = %#v %v", status, err)
	}
	if _, err := fixture.Status(context.Background(), "ghost"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("unknown status = %v", err)
	}
	all, err := fixture.StatusAll(context.Background())
	if err != nil || len(all) != 2 || all[0].Name != "alpha" || all[1].Name != "beta" || !all[0].Installed || all[1].Installed {
		t.Fatalf("status of every instance = %#v %v", all, err)
	}
}

func TestStatusSurvivesAnUnavailableServiceManager(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	fixture.manager.stateErr = errors.New("failed to connect to bus")
	status, err := fixture.Status(context.Background(), "alpha")
	if err != nil || !status.Installed || status.Connected || !strings.Contains(status.State, "failed to connect to bus") {
		t.Fatalf("status without a service manager = %#v %v", status, err)
	}
}

func TestStatusAllWithoutAnyInstance(t *testing.T) {
	fixture := newTestHost(t)
	all, err := fixture.StatusAll(context.Background())
	if err != nil || len(all) != 0 {
		t.Fatalf("empty listing = %#v %v", all, err)
	}
	mustNotExist(t, fixture.ConfigDir)
}

func TestUninstallKeepsTheUnitWhenTheServiceManagerCannotBeAsked(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	fixture.manager.stateErr = errors.New("launchctl print failed (exit 1): Operation not permitted")
	_, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha", PurgeEnv: true})
	if !errors.Is(err, ErrStopUnconfirmed) || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Fatalf("uninstall without a confirmed stop = %v", err)
	}
	mustExist(t, fixture.manager.UnitPath("alpha"))
	mustExist(t, fixture.EnvPath("alpha"))
	if fixture.manager.count("removed") != 0 {
		t.Fatal("the unit was removed although the service manager did not confirm the stop")
	}
}
