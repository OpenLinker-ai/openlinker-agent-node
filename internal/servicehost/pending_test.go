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
	claimant, err := fixture.OpenRun("alpha")
	if err != nil || !claimant.MayServe() {
		t.Fatalf("the process that claimed the pending start was refused: %v", err)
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
