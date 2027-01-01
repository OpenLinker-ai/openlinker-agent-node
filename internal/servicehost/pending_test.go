package servicehost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
)

func pendingPath(fixture *testHost, name string) string {
	return filepath.Join(fixture.ServiceDir(name), pendingInstallName)
}

func TestInstallKeepsAPendingRecordFromBeforeTheUnitUntilItCommits(t *testing.T) {
	fixture := newTestHost(t)
	var written []string
	fixture.writeFile = func(path string, raw []byte) error {
		written = append(written, filepath.Base(path))
		return appfiles.WritePrivateFile(path, raw)
	}
	sawPending := false
	fixture.manager.onStart = func(name string) {
		_, err := os.Lstat(pendingPath(fixture, name))
		sawPending = err == nil
		run, err := fixture.OpenRun(name)
		if err != nil {
			panic(err)
		}
		if !run.MayServe() {
			panic("the process that claimed the start was refused")
		}
		run.Report(PhaseLocked, ReasonNone)
		run.Report(PhaseReady, ReasonNone)
	}
	fixture.manager.stateHook = func(name string, _ int) (UnitState, error, bool) {
		if _, err := os.Lstat(pendingPath(fixture, name)); err != nil {
			panic("the pending record was removed before the install committed")
		}
		return UnitState{}, nil, false
	}
	if _, err := fixture.installAlpha(t, context.Background()); err != nil {
		t.Fatal(err)
	}
	if !sawPending {
		t.Fatal("the unit was started without a pending record")
	}
	order := strings.Join(written, ",")
	pending, unit := strings.Index(order, pendingInstallName), strings.Index(order, filepath.Base(fixture.manager.UnitPath("alpha")))
	if pending < 0 || unit < 0 || pending > unit {
		t.Fatalf("the unit was published before the pending record: %s", order)
	}
	mustNotExist(t, pendingPath(fixture, "alpha"))
}

func TestFailedInstallClearsThePendingRecordOnlyWhenTheRollbackCompletes(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseExited)
	if _, err := fixture.installAlpha(t, context.Background()); !errors.Is(err, ErrStartFailed) {
		t.Fatal(err)
	}
	mustNotExist(t, pendingPath(fixture, "alpha"))

	stuck := newTestHost(t)
	stuck.reportOnStart(PhaseStarting, PhaseExited)
	stuck.manager.stopKeeps = true
	if _, err := stuck.installAlpha(t, context.Background()); !errors.Is(err, ErrRollbackIncomplete) {
		t.Fatal(err)
	}
	mustExist(t, pendingPath(stuck, "alpha"))
	mustExist(t, stuck.manager.UnitPath("alpha"))
	run, err := stuck.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if run.MayServe() {
		t.Fatal("a unit whose rollback did not finish may still serve")
	}
}

func TestRunServesDuringAPendingInstallOnlyWhenItClaimedThatStart(t *testing.T) {
	fixture := newTestHost(t)
	dir := seedService(t, fixture, "alpha", "OPENLINKER_URL=https://core.example")
	id := strings.Repeat("d", 32)
	plain, err := fixture.OpenRun("alpha")
	if err != nil || !plain.MayServe() {
		t.Fatalf("a service without a pending install was refused: %v", err)
	}
	if err := writePendingInstall(dir, id); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	installer, err := appfiles.AcquireLock(filepath.Join(dir, installLockName))
	if err != nil {
		t.Fatal(err)
	}
	defer installer.Release()
	claimant, err := fixture.OpenRun("alpha")
	if err != nil || !claimant.MayServe() {
		t.Fatalf("the process that claimed the pending start of a live installer was refused: %v", err)
	}
	restarted, err := fixture.OpenRun("alpha")
	if err != nil || restarted.MayServe() {
		t.Fatalf("a restart during a pending install may serve: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(strings.Repeat("e", 32)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	foreign, err := fixture.OpenRun("alpha")
	if err != nil || foreign.MayServe() {
		t.Fatalf("a process that claimed another start may serve: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, pendingInstallName), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable, err := fixture.OpenRun("alpha")
	if err != nil || unreadable.MayServe() {
		t.Fatalf("an unreadable pending record was treated as absent: %v", err)
	}
}

func TestIncompleteInstallIsReportedRefusedAndCleanedUpByUninstall(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	dir := fixture.ServiceDir("alpha")
	if err := writePendingInstall(dir, strings.Repeat("d", 32)); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	status, err := fixture.Status(ctx, "alpha")
	if err != nil || !status.Incomplete || status.Connected || !strings.Contains(status.State, "incomplete") {
		t.Fatalf("status of an incomplete install = %#v %v", status, err)
	}
	_, err = fixture.Install(ctx, InstallOptions{Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha"))})
	if !errors.Is(err, ErrInstallIncomplete) || !strings.Contains(err.Error(), "service uninstall --name alpha") {
		t.Fatalf("install over an incomplete install = %v", err)
	}
	if err := fixture.Restart(ctx, "alpha"); !errors.Is(err, ErrInstallIncomplete) {
		t.Fatalf("restart of an incomplete install = %v", err)
	}
	if fixture.manager.count("restart") != 0 {
		t.Fatal("an incomplete install was restarted")
	}
	if _, err := fixture.Uninstall(ctx, UninstallOptions{Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	mustNotExist(t, pendingPath(fixture, "alpha"))
	mustNotExist(t, fixture.manager.UnitPath("alpha"))
	mustExist(t, fixture.EnvPath("alpha"))
	if status, err = fixture.Status(ctx, "alpha"); err != nil || status.Incomplete {
		t.Fatalf("status after the cleanup = %#v %v", status, err)
	}
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	if _, err := fixture.Install(ctx, InstallOptions{Name: "alpha", EnvFile: fixture.EnvPath("alpha")}); err != nil {
		t.Fatalf("install after the cleanup: %v", err)
	}

	orphan := newTestHost(t)
	orphanDir := seedService(t, orphan, "beta", testDataDirKey+"="+orphan.dataDir("beta"))
	if err := writePendingInstall(orphanDir, strings.Repeat("d", 32)); err != nil {
		t.Fatal(err)
	}
	if _, err := orphan.Install(ctx, InstallOptions{Name: "beta", EnvFile: orphan.EnvPath("beta")}); !errors.Is(err, ErrInstallIncomplete) {
		t.Fatalf("install over a pending record without a unit = %v", err)
	}
	if _, err := orphan.Uninstall(ctx, UninstallOptions{Name: "beta", PurgeEnv: true}); err != nil {
		t.Fatal(err)
	}
	mustNotExist(t, orphan.ServiceDir("beta"))
}

func TestRunDoesNotServeAPendingInstallWhoseInstallerIsGone(t *testing.T) {
	fixture := newTestHost(t)
	dir := seedService(t, fixture, "alpha", "OPENLINKER_URL=https://core.example")
	id := strings.Repeat("d", 32)
	request := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writePendingInstall(dir, id); err != nil {
		t.Fatal(err)
	}
	request()
	orphan, err := fixture.OpenRun("alpha")
	if err != nil || orphan.startID != id {
		t.Fatalf("the surviving start request was not claimed: %q %v", orphan.startID, err)
	}
	if orphan.MayServe() {
		t.Fatal("a start claimed after the installer died may serve")
	}
	request()
	released, err := appfiles.AcquireLock(filepath.Join(dir, installLockName))
	if err != nil {
		t.Fatal(err)
	}
	if err := released.Release(); err != nil {
		t.Fatal(err)
	}
	if stale, err := fixture.OpenRun("alpha"); err != nil || stale.startID != id || stale.MayServe() {
		t.Fatalf("a lock file that nobody holds counted as a live installer: %v", err)
	}
	request()
	installer, err := appfiles.AcquireLock(filepath.Join(dir, installLockName))
	if err != nil {
		t.Fatal(err)
	}
	claimant, err := fixture.OpenRun("alpha")
	if err != nil || !claimant.MayServe() {
		t.Fatalf("the start of a live installer was refused: %v", err)
	}
	if err := installer.Release(); err != nil {
		t.Fatal(err)
	}
	if claimant.MayServe() {
		t.Fatal("the installer went away before the decision and the start may still serve")
	}
	if err := os.Remove(filepath.Join(dir, installLockName)); err != nil {
		t.Fatal(err)
	}
	request()
	if absent, err := fixture.OpenRun("alpha"); err != nil || absent.MayServe() {
		t.Fatalf("a missing install lock counted as a live installer: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, installLockName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checking a missing install lock created or changed it: %v", err)
	}
	if err := os.Symlink(filepath.Join(fixture.root, "elsewhere-lock"), filepath.Join(dir, installLockName)); err != nil {
		t.Fatal(err)
	}
	request()
	if unsafe, err := fixture.OpenRun("alpha"); err != nil || unsafe.MayServe() {
		t.Fatalf("an unusable install lock counted as a live installer: %v", err)
	}
	mustNotExist(t, filepath.Join(fixture.root, "elsewhere-lock"))
}

func TestInstallHoldsItsOwnLockFromBeforePublicationUntilItEnds(t *testing.T) {
	held := func(fixture *testHost) bool {
		lock, err := appfiles.AcquireLock(filepath.Join(fixture.ServiceDir("alpha"), installLockName))
		if err == nil {
			_ = lock.Release()
			return false
		}
		return errors.Is(err, appfiles.ErrLockBusy)
	}
	for label, phases := range map[string][]Phase{
		"commit":   {PhaseStarting, PhaseLocked, PhaseReady},
		"rollback": {PhaseStarting, PhaseExited},
	} {
		t.Run(label, func(t *testing.T) {
			fixture := newTestHost(t)
			var unheld []string
			check := func(moment string) {
				if !held(fixture) {
					unheld = append(unheld, moment)
				}
			}
			fixture.writeFile = func(path string, raw []byte) error {
				if base := filepath.Base(path); base == pendingInstallName || base == startRequestName || path == fixture.manager.UnitPath("alpha") {
					check("writing " + base)
				}
				return appfiles.WritePrivateFile(path, raw)
			}
			fixture.manager.onStart = func(name string) {
				check("start")
				run, err := fixture.OpenRun(name)
				if err != nil {
					panic(err)
				}
				for _, phase := range phases {
					reason := ReasonNone
					if phase == PhaseExited {
						reason = ReasonStartFailed
					}
					run.Report(phase, reason)
				}
			}
			fixture.manager.onStop = func(string) { check("stop during the rollback") }
			fixture.manager.stateHook = func(string, int) (UnitState, error, bool) {
				check("manager query")
				return UnitState{}, nil, false
			}
			_, err := fixture.installAlpha(t, context.Background())
			if (label == "commit") != (err == nil) {
				t.Fatalf("install = %v", err)
			}
			if len(unheld) != 0 {
				t.Fatalf("the install lock was not held while: %v", unheld)
			}
			if held(fixture) {
				t.Fatal("the install lock outlived the install")
			}
		})
	}
}
