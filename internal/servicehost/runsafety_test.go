package servicehost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenRunRejectsAnUnsafeServiceDirectoryBeforeItReadsOrWrites(t *testing.T) {
	id := strings.Repeat("a", 32)
	target := func(t *testing.T, fixture *testHost) string {
		t.Helper()
		dir := filepath.Join(fixture.root, "redirected")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, EnvFileName), []byte("OPENLINKER_URL=https://redirected.example\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	for kind, prepare := range map[string]func(t *testing.T, fixture *testHost) (victim string){
		"the instance directory was replaced by a symbolic link": func(t *testing.T, fixture *testHost) string {
			victim := target(t, fixture)
			if err := os.MkdirAll(fixture.servicesRoot(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victim, fixture.ServiceDir("alpha")); err != nil {
				t.Fatal(err)
			}
			return victim
		},
		"the services root was replaced by a symbolic link": func(t *testing.T, fixture *testHost) string {
			victim := target(t, fixture)
			elsewhere := filepath.Join(fixture.root, "other-services")
			if err := os.MkdirAll(elsewhere, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(victim, filepath.Join(elsewhere, "alpha")); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(fixture.servicesRoot()), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, fixture.servicesRoot()); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(elsewhere, "alpha")
		},
		"the instance directory is a regular file": func(t *testing.T, fixture *testHost) string {
			if err := os.MkdirAll(fixture.servicesRoot(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fixture.ServiceDir("alpha"), []byte("occupied"), 0o600); err != nil {
				t.Fatal(err)
			}
			return ""
		},
	} {
		t.Run(kind, func(t *testing.T) {
			fixture := newTestHost(t)
			victim := prepare(t, fixture)
			run, err := fixture.OpenRun("alpha")
			if !errors.Is(err, ErrUnsafePath) || run != nil {
				t.Fatalf("service run accepted an unsafe service directory: %v", err)
			}
			if victim == "" {
				return
			}
			if names := strings.Join(leftovers(t, victim), ","); names != EnvFileName+","+startRequestName {
				t.Fatalf("service run read or wrote through the redirected directory: %s", names)
			}
		})
	}
}

func TestStartFileCleanupLeavesUnrelatedFilesAlone(t *testing.T) {
	fixture := newTestHost(t)
	dir := fixture.ServiceDir("alpha")
	if err := os.MkdirAll(filepath.Join(dir, "start-archive"), 0o700); err != nil {
		t.Fatal(err)
	}
	stale := strings.Repeat("e", 32)
	unrelated := []string{
		"start-backup.env", "start-notes.txt", "start-zzzz.json", "start-" + strings.Repeat("g", 32) + ".json",
		"start-" + stale + ".json.bak", "start-claim-notes", "start-claim-" + stale + ".txt", "start-requests", "starting-point",
		filepath.Join("start-archive", "kept.txt"),
	}
	for _, name := range unrelated {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("operator file"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stray := func() {
		t.Helper()
		for _, name := range []string{startRequestName, markerName(stale), startClaimPrefix + stale} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(stale+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	intact := func(moment string) {
		t.Helper()
		for _, name := range unrelated {
			if raw, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(raw) != "operator file" {
				t.Fatalf("%s removed or changed %s: %v", moment, name, err)
			}
		}
		for _, name := range []string{startRequestName, markerName(stale), startClaimPrefix + stale} {
			mustNotExist(t, filepath.Join(dir, name))
		}
	}
	ctx := context.Background()
	stray()
	fixture.reportOnStart(PhaseStarting, PhaseExited)
	if _, err := fixture.installAlpha(t, ctx); !errors.Is(err, ErrStartFailed) {
		t.Fatal(err)
	}
	intact("a failed install")
	stray()
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	if _, err := fixture.installAlpha(t, ctx); err != nil {
		t.Fatal(err)
	}
	intact("an install")
	stray()
	if _, err := fixture.Uninstall(ctx, UninstallOptions{Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	intact("a default uninstall")
	stray()
	if _, err := fixture.Uninstall(ctx, UninstallOptions{Name: "alpha", PurgeEnv: true}); err != nil {
		t.Fatal(err)
	}
	intact("an uninstall with --purge-env")
	mustNotExist(t, fixture.EnvPath("alpha"))
}

func TestInstallResolvesNestedSymbolicLinksLikeTheFilesystem(t *testing.T) {
	fixture := newTestHost(t)
	data, other := filepath.Join(fixture.root, "data"), filepath.Join(fixture.root, "other")
	for _, dir := range []string{data, filepath.Join(other, "subdir"), filepath.Join(other, "runtime"), filepath.Join(data, "runtime")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(other, "subdir"), filepath.Join(data, "nested")); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"link": "nested/../runtime", "future-link": "nested/../future", "deep-link": "./nested/../subdir/../runtime/."} {
		if err := os.Symlink(target, filepath.Join(data, link)); err != nil {
			t.Fatal(err)
		}
	}
	viaLink, err := os.Stat(filepath.Join(data, "link"))
	if err != nil {
		t.Fatal(err)
	}
	real, err := os.Stat(filepath.Join(other, "runtime"))
	if err != nil || !os.SameFile(viaLink, real) {
		t.Fatalf("the fixture does not resolve the way the scenario needs: %v", err)
	}
	install := func(name, dataDir string) error {
		fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
		_, err := fixture.Install(context.Background(), InstallOptions{Name: name, EnvFile: fixture.envFile(t, testDataDirKey+"="+dataDir)})
		return err
	}
	if err := install("existing", filepath.Join(other, "runtime")); err != nil {
		t.Fatal(err)
	}
	if err := install("future", filepath.Join(other, "future", "store")); err != nil {
		t.Fatal(err)
	}
	for label, alias := range map[string]string{
		"a link whose target climbs out of another link":         filepath.Join(data, "link"),
		"the same link with extra dot components in its target":  filepath.Join(data, "deep-link"),
		"a missing directory below a link to a missing target":   filepath.Join(data, "future-link", "store"),
		"a missing directory below such a link, in another case": filepath.Join(data, "future-link", "STORE"),
	} {
		if err := install("alias", alias); !errors.Is(err, ErrDataDirConflict) {
			t.Fatalf("%s was not recognised as an installed data directory: %v", label, err)
		}
		mustNotExist(t, fixture.manager.UnitPath("alias"))
	}
	if err := install("lexical", filepath.Join(data, "runtime")); err != nil {
		t.Fatalf("the directory that a lexical reading of the link names was rejected: %v", err)
	}
}

func TestInstallDoesNotAcceptAStoppingJobWithAMatchingLiveProcess(t *testing.T) {
	for _, detail := range []string{"deactivating (stop-sigterm)", "maintenance", "reloading", "loaded but not running"} {
		t.Run(detail, func(t *testing.T) {
			fixture := newTestHost(t)
			current := fixture.reportAndKeep(PhaseStarting, PhaseLocked, PhaseReady)
			rollingBack := false
			fixture.manager.onStop = func(string) { rollingBack = true }
			fixture.manager.stateHook = func(string, int) (UnitState, error, bool) {
				if current() == nil || rollingBack {
					return UnitState{}, nil, false
				}
				return UnitState{Job: JobUnsettled, PID: os.Getpid(), Detail: detail}, nil, true
			}
			started := fixture.clock.Now()
			report, err := fixture.installAlpha(t, context.Background())
			if !errors.Is(err, ErrStartFailed) || report.Connected || !strings.Contains(err.Error(), "service manager") {
				t.Fatalf("a job that the manager does not confirm as running was accepted: %#v, %v", report, err)
			}
			if fixture.clock.Now().Sub(started) < fixture.StartTimeout {
				t.Fatal("an unsettled answer was not retried until the limit")
			}
			mustNotExist(t, fixture.manager.UnitPath("alpha"))
		})
	}
}

func TestRemovalNeedsAConfirmedStop(t *testing.T) {
	for label, answer := range map[string]UnitState{
		"a job that is still stopping":         {Job: JobUnsettled, PID: 4242, Detail: "deactivating (stop-sigterm)"},
		"a job that may be started again":      {Job: JobUnsettled, Detail: "spawn scheduled"},
		"an answer without a recognised state": {},
		"a job that is still running":          {Job: JobRunning, PID: 4242, Detail: "running"},
	} {
		t.Run(label, func(t *testing.T) {
			fixture := newTestHost(t)
			installReady(t, fixture, "alpha")
			fixture.manager.stateHook = func(string, int) (UnitState, error, bool) { return answer, nil, true }
			_, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha", PurgeEnv: true})
			if !errors.Is(err, ErrStopUnconfirmed) {
				t.Fatalf("uninstall removed a job that was not confirmed stopped: %v", err)
			}
			mustExist(t, fixture.manager.UnitPath("alpha"))
			mustExist(t, fixture.EnvPath("alpha"))
			if fixture.manager.count("removed") != 0 {
				t.Fatal("the unit was removed without a confirmed stop")
			}
		})
	}
}

func TestUninstallStopsTheJobEvenWhenTheUnitFileIsGone(t *testing.T) {
	ctx := context.Background()
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	if err := writePendingInstall(fixture.ServiceDir("alpha"), strings.Repeat("d", 32)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fixture.manager.UnitPath("alpha")); err != nil {
		t.Fatal(err)
	}
	status, err := fixture.Status(ctx, "alpha")
	if err != nil || status.Installed || !status.Active || status.PID != os.Getpid() || !strings.Contains(status.State, "running") ||
		!strings.Contains(status.State, "unit file is missing") {
		t.Fatalf("status of a loaded job without its unit file = %#v %v", status, err)
	}
	fixture.manager.stopKeeps = true
	if _, err := fixture.Uninstall(ctx, UninstallOptions{Name: "alpha", PurgeEnv: true}); !errors.Is(err, ErrStopUnconfirmed) {
		t.Fatalf("uninstall reported success while the job kept running: %v", err)
	}
	mustExist(t, fixture.EnvPath("alpha"))
	mustExist(t, pendingPath(fixture, "alpha"))
	if fixture.manager.count("stop alpha") != 1 {
		t.Fatalf("the service manager was not asked to stop the job: %v", fixture.manager.recorded())
	}
	fixture.manager.stopKeeps = false
	report, err := fixture.Uninstall(ctx, UninstallOptions{Name: "alpha", PurgeEnv: true})
	if err != nil || report.UnitRemoved || !report.EnvRemoved {
		t.Fatalf("uninstall of a loaded job without its unit file = %#v %v", report, err)
	}
	if fixture.manager.count("stop alpha") != 2 || fixture.manager.active["alpha"] {
		t.Fatalf("the job was not stopped: %v", fixture.manager.recorded())
	}
	mustNotExist(t, fixture.ServiceDir("alpha"))

	retained := newTestHost(t)
	installReady(t, retained, "beta")
	for round := 0; round < 2; round++ {
		if _, err := retained.Uninstall(ctx, UninstallOptions{Name: "beta"}); err != nil {
			t.Fatalf("uninstall round %d: %v", round, err)
		}
	}
	if status, err := retained.Status(ctx, "beta"); err != nil || status.Installed || status.Active || status.State != "not installed" {
		t.Fatalf("status of a retained instance = %#v %v", status, err)
	}
	if retained.manager.count("stop beta") != 2 {
		t.Fatalf("a repeated uninstall did not ask the service manager again: %v", retained.manager.recorded())
	}
}
