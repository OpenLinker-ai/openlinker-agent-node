package servicehost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const tokenCanary = "synthetic-agent-token-canary"

func installReady(t *testing.T, fixture *testHost, name string) InstallReport {
	t.Helper()
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	report, err := fixture.Install(context.Background(), InstallOptions{
		Name:    name,
		EnvFile: fixture.envFile(t, "OPENLINKER_AGENT_TOKEN="+tokenCanary, testDataDirKey+"="+fixture.dataDir(name)),
	})
	if err != nil {
		t.Fatalf("install %s: %v", name, err)
	}
	return report
}

func TestInstallWritesPrivateFilesStartsAndConfirmsReady(t *testing.T) {
	fixture := newTestHost(t)
	source := fixture.envFile(t, "# operator note", "OPENLINKER_AGENT_TOKEN="+tokenCanary, testDataDirKey+"="+fixture.dataDir("alpha"), "PADDED= kept ")
	want, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	started := fixture.clock.Now()
	report, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: source})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Connected || report.Name != "alpha" || report.UnitPath != fixture.manager.UnitPath("alpha") ||
		report.EnvPath != fixture.EnvPath("alpha") || report.LogLocation != "fake-log alpha" || len(report.Warnings) != 0 {
		t.Fatalf("report = %#v", report)
	}
	if fixture.clock.Now().Sub(started) >= fixture.StartTimeout {
		t.Fatal("a ready service still waited for the whole limit")
	}
	if info := mustExist(t, fixture.ServiceDir("alpha")); info.Mode().Perm() != 0o700 || !info.IsDir() {
		t.Fatalf("service directory mode = %v", info.Mode())
	}
	if info := mustExist(t, fixture.EnvPath("alpha")); info.Mode().Perm() != 0o600 || !info.Mode().IsRegular() {
		t.Fatalf("service.env mode = %v", info.Mode())
	}
	got, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("service.env is not a byte copy of the source: %v", err)
	}
	if filepath.Dir(fixture.EnvPath("alpha")) != filepath.Join(fixture.ConfigDir, "openlinker-agent-node", "services", "alpha") ||
		filepath.Base(fixture.EnvPath("alpha")) != "service.env" {
		t.Fatalf("unexpected env path %s", fixture.EnvPath("alpha"))
	}
	unit, err := os.ReadFile(report.UnitPath)
	if err != nil {
		t.Fatal(err)
	}
	wantUnit, _ := fixture.manager.Unit(UnitSpec{
		Name: "alpha", Executable: fixture.Executable, Arguments: []string{"service", "run", "--name", "alpha"},
		WorkingDirectory: fixture.HomeDir, Path: fixture.manager.DefaultPath(), HomeDir: fixture.HomeDir, ConfigDir: fixture.ConfigDir,
		StopTimeout: fixture.StopTimeout,
	})
	if !bytes.Equal(unit, wantUnit) {
		t.Fatalf("unit = %s\nwant %s", unit, wantUnit)
	}
	if strings.Contains(string(unit), tokenCanary) {
		t.Fatal("the unit file contains a credential")
	}
	if fixture.manager.count("start alpha") != 1 || fixture.manager.count("stop") != 0 || fixture.manager.count("removed") != 0 {
		t.Fatalf("manager calls = %v", fixture.manager.recorded())
	}
	if names := strings.Join(leftovers(t, fixture.ServiceDir("alpha")), ","); names != "service.env,status.json" {
		t.Fatalf("service directory holds %s", names)
	}
	mustNotExist(t, fixture.dataDir("alpha"))
}

func TestInstallRejectsInvalidConfigurationBeforeWritingAnything(t *testing.T) {
	fixture := newTestHost(t)
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name:    "alpha",
		EnvFile: fixture.envFile(t, "TEST_INVALID=1", "OPENLINKER_AGENT_TOKEN="+tokenCanary, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if err == nil || !strings.Contains(err.Error(), "TEST_INVALID must be a non-negative integer") {
		t.Fatalf("validation error = %v", err)
	}
	if strings.Contains(err.Error(), tokenCanary) {
		t.Fatal("validation error echoed a credential")
	}
	mustNotExist(t, fixture.ConfigDir)
	mustNotExist(t, fixture.manager.unitDir)
	if len(fixture.manager.recorded()) != 0 {
		t.Fatalf("manager was used: %v", fixture.manager.recorded())
	}
}

func TestInstallRejectsUnreadableOrMalformedEnvFile(t *testing.T) {
	fixture := newTestHost(t)
	for name, path := range map[string]string{
		"missing":   filepath.Join(fixture.root, "absent.env"),
		"malformed": fixture.envFile(t, "OPENLINKER_AGENT_TOKEN \""+tokenCanary+"\""),
		"directory": fixture.root,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: path})
			if err == nil || strings.Contains(err.Error(), tokenCanary) {
				t.Fatalf("env file error = %v", err)
			}
			mustNotExist(t, fixture.ConfigDir)
			if len(fixture.manager.recorded()) != 0 {
				t.Fatalf("manager was used: %v", fixture.manager.recorded())
			}
		})
	}
}

func TestInstallRejectsInvalidName(t *testing.T) {
	fixture := newTestHost(t)
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "../escape", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrInvalidName) {
		t.Fatalf("name error = %v", err)
	}
	mustNotExist(t, fixture.ConfigDir)
}

func TestInstallRejectsRelativeOrMissingDataDir(t *testing.T) {
	for name, lines := range map[string][]string{
		"relative":     {testDataDirKey + "=data/alpha"},
		"dot relative": {testDataDirKey + "=./alpha"},
		"empty":        {testDataDirKey + "="},
		"unset":        {"OPENLINKER_AGENT_TOKEN=" + tokenCanary},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newTestHost(t)
			_, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: fixture.envFile(t, lines...)})
			if !errors.Is(err, ErrDataDirNotAbsolute) || !strings.Contains(err.Error(), testDataDirKey) {
				t.Fatalf("data directory error = %v", err)
			}
			mustNotExist(t, fixture.ConfigDir)
			if len(fixture.manager.recorded()) != 0 {
				t.Fatalf("manager was used: %v", fixture.manager.recorded())
			}
		})
	}
}

func TestInstallRejectsDataDirOfInstalledInstance(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	shared := fixture.dataDir("alpha")
	parentAlias := filepath.Join(fixture.root, "parent-alias")
	if err := os.Symlink(filepath.Dir(shared), parentAlias); err != nil {
		t.Fatal(err)
	}
	attempt := func(name, dataDir string) error {
		_, err := fixture.Install(context.Background(), InstallOptions{
			Name: name, EnvFile: fixture.envFile(t, testDataDirKey+"="+dataDir),
		})
		return err
	}
	for label, dataDir := range map[string]string{
		"identical path":                shared,
		"unclean path":                  filepath.Dir(shared) + "/./alpha/",
		"symlinked parent, missing dir": filepath.Join(parentAlias, "alpha"),
	} {
		err := attempt("beta", dataDir)
		if !errors.Is(err, ErrDataDirConflict) || !strings.Contains(err.Error(), "alpha") {
			t.Fatalf("%s: conflict error = %v", label, err)
		}
		mustNotExist(t, fixture.ServiceDir("beta"))
		mustNotExist(t, fixture.manager.UnitPath("beta"))
	}
	if err := os.MkdirAll(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	directAlias := filepath.Join(fixture.root, "direct-alias")
	if err := os.Symlink(shared, directAlias); err != nil {
		t.Fatal(err)
	}
	for label, dataDir := range map[string]string{
		"symlink to existing dir":        directAlias,
		"symlinked parent, existing dir": filepath.Join(parentAlias, "alpha"),
	} {
		if err := attempt("beta", dataDir); !errors.Is(err, ErrDataDirConflict) {
			t.Fatalf("%s: conflict error = %v", label, err)
		}
		mustNotExist(t, fixture.ServiceDir("beta"))
	}
	if fixture.manager.count("start") != 1 {
		t.Fatalf("a rejected install reached the service manager: %v", fixture.manager.recorded())
	}
	if err := attempt("beta", fixture.dataDir("beta")); err != nil {
		t.Fatalf("a distinct data directory was rejected: %v", err)
	}
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	if err := attempt("gamma", shared); err != nil {
		t.Fatalf("the data directory of an uninstalled instance stayed reserved: %v", err)
	}
}

func TestInstallFailsClosedWhenAnInstalledInstanceCannotBeRead(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	if err := os.WriteFile(fixture.EnvPath("alpha"), []byte("not an assignment "+tokenCanary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "beta", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("beta")),
	})
	if err == nil || !strings.Contains(err.Error(), "alpha") || strings.Contains(err.Error(), tokenCanary) {
		t.Fatalf("unreadable sibling error = %v", err)
	}
	mustNotExist(t, fixture.ServiceDir("beta"))
}

func TestInstallRejectsDuplicateName(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	before, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, "CHANGED=1", testDataDirKey+"="+fixture.dataDir("other")),
	})
	if !errors.Is(err, ErrAlreadyInstalled) {
		t.Fatalf("duplicate error = %v", err)
	}
	after, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("a rejected duplicate install changed service.env")
	}
	if fixture.manager.count("start") != 1 || fixture.manager.count("stop") != 0 {
		t.Fatalf("manager calls = %v", fixture.manager.recorded())
	}
}

func assertRolledBack(t *testing.T, fixture *testHost, name string) {
	t.Helper()
	mustNotExist(t, fixture.manager.UnitPath(name))
	if fixture.manager.count("stop "+name) == 0 || fixture.manager.count("removed "+name) == 0 {
		t.Fatalf("rollback did not stop and remove the unit: %v", fixture.manager.recorded())
	}
	if info := mustExist(t, fixture.EnvPath(name)); info.Mode().Perm() != 0o600 {
		t.Fatalf("retained service.env mode = %v", info.Mode())
	}
	for _, entry := range leftovers(t, fixture.ServiceDir(name)) {
		if strings.HasPrefix(entry, "start-") {
			t.Fatalf("rollback left a start marker: %s", entry)
		}
	}
	mustNotExist(t, fixture.dataDir(name))
}

func TestInstallRollsBackWhenServiceExits(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseExited)
	started := fixture.clock.Now()
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, "OPENLINKER_AGENT_TOKEN="+tokenCanary, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) || !strings.Contains(err.Error(), ReasonDataDirInUse.Description()) || errors.Is(err, ErrRollbackIncomplete) {
		t.Fatalf("exit error = %v", err)
	}
	if fixture.clock.Now().Sub(started) >= fixture.StartTimeout {
		t.Fatal("a reported exit still waited for the whole limit")
	}
	assertRolledBack(t, fixture, "alpha")
}

func TestInstallSucceedsWithNoticeWhenLockedButNotReady(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseLocked)
	started := fixture.clock.Now()
	report, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if err != nil {
		t.Fatalf("a locked service was not accepted: %v", err)
	}
	if report.Connected {
		t.Fatal("a service that never became ready was reported as connected")
	}
	if fixture.clock.Now().Sub(started) < fixture.StartTimeout {
		t.Fatal("the install did not wait for the whole limit before accepting a locked service")
	}
	mustExist(t, fixture.manager.UnitPath("alpha"))
	if fixture.manager.count("stop") != 0 {
		t.Fatalf("a locked service was stopped: %v", fixture.manager.recorded())
	}
}

func TestInstallFailsWhenServiceNeverReports(t *testing.T) {
	fixture := newTestHost(t)
	started := fixture.clock.Now()
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) || !strings.Contains(err.Error(), "data directory") {
		t.Fatalf("silent service error = %v", err)
	}
	if fixture.clock.Now().Sub(started) < fixture.StartTimeout {
		t.Fatal("the install gave up before the limit")
	}
	assertRolledBack(t, fixture, "alpha")
}

func TestInstallIgnoresStaleAndLateMarkers(t *testing.T) {
	fixture := newTestHost(t)
	dir := fixture.ServiceDir("alpha")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := strings.Repeat("e", 32)
	if err := writeMarker(dir, stale, marker{StartID: stale, Phase: PhaseReady, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(stale+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	late := strings.Repeat("f", 32)
	var requested string
	fixture.manager.onStart = func(string) {
		raw, err := os.ReadFile(filepath.Join(dir, startRequestName))
		if err != nil {
			panic(err)
		}
		requested = strings.TrimSpace(string(raw))
		mustNotExist(t, filepath.Join(dir, markerName(stale)))
		if err := writeMarker(dir, late, marker{StartID: late, Phase: PhaseReady, PID: os.Getpid()}); err != nil {
			panic(err)
		}
		if err := writeMarker(dir, stale, marker{StartID: stale, Phase: PhaseReady, PID: os.Getpid()}); err != nil {
			panic(err)
		}
	}
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) {
		t.Fatalf("markers of other starts were taken for this one: %v", err)
	}
	if len(fixture.ids) != 1 || requested != fixture.ids[0] || requested == stale {
		t.Fatalf("start request = %q, generated %v", requested, fixture.ids)
	}
	assertRolledBack(t, fixture, "alpha")

	fixture.manager.onStart = func(name string) {
		run, err := fixture.OpenRun(name)
		if err != nil {
			panic(err)
		}
		if err := writeMarker(dir, late, marker{StartID: late, Phase: PhaseExited, PID: os.Getpid(), Reason: ReasonStartFailed}); err != nil {
			panic(err)
		}
		run.Report(PhaseLocked, ReasonNone)
		run.Report(PhaseReady, ReasonNone)
	}
	report, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if err != nil || !report.Connected {
		t.Fatalf("a late marker of an older start failed this one: %v", err)
	}
	if len(fixture.ids) != 2 || fixture.ids[0] == fixture.ids[1] {
		t.Fatalf("start identifiers were reused: %v", fixture.ids)
	}
}

func TestInstallFailsWhenReportingProcessIsGone(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseLocked)
	fixture.ProcessAlive = func(int) bool { return false }
	started := fixture.clock.Now()
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) {
		t.Fatalf("a dead process was accepted: %v", err)
	}
	if fixture.clock.Now().Sub(started) >= fixture.StartTimeout {
		t.Fatal("a dead process was only noticed at the limit")
	}
	assertRolledBack(t, fixture, "alpha")
}

func TestInstallFailsWhenAnotherProcessAnswered(t *testing.T) {
	fixture := newTestHost(t)
	fixture.manager.onStart = func(name string) {
		run, err := fixture.OpenRun(name)
		if err != nil {
			panic(err)
		}
		run.Report(PhaseLocked, ReasonNone)
		run.Report(PhaseReady, ReasonNone)
		fixture.manager.mu.Lock()
		fixture.manager.pid[name] = os.Getpid() + 1
		fixture.manager.mu.Unlock()
	}
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) || !strings.Contains(err.Error(), "another process") {
		t.Fatalf("a marker of a foreign process was accepted: %v", err)
	}
	assertRolledBack(t, fixture, "alpha")
}

func TestInstallRollsBackWhenStartCommandFails(t *testing.T) {
	fixture := newTestHost(t)
	fixture.manager.startErr = errors.New("bootstrap failed: 5: input/output error")
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) || !strings.Contains(err.Error(), "bootstrap failed") {
		t.Fatalf("start command error = %v", err)
	}
	assertRolledBack(t, fixture, "alpha")
}

func TestInstallReportsIncompleteRollback(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseExited)
	fixture.manager.stopKeeps = true
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) || !errors.Is(err, ErrRollbackIncomplete) || !strings.Contains(err.Error(), "service uninstall") {
		t.Fatalf("incomplete rollback error = %v", err)
	}
	mustExist(t, fixture.manager.UnitPath("alpha"))
	if fixture.manager.count("removed") != 0 {
		t.Fatal("the unit was removed before it was confirmed stopped")
	}
}

func TestInstallWarnsWhenExecutableIsNotOnServicePath(t *testing.T) {
	executable := func(t *testing.T, dir, name string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	for name, scenario := range map[string]struct {
		prepare func(t *testing.T, fixture *testHost) []string
		warn    bool
	}{
		"bare name missing from the unit PATH": {warn: true, prepare: func(t *testing.T, fixture *testHost) []string {
			return []string{"TEST_EXECUTABLE=claude"}
		}},
		"bare name present on the unit PATH": {prepare: func(t *testing.T, fixture *testHost) []string {
			executable(t, fixture.manager.defaultPath, "claude", 0o755)
			return []string{"TEST_EXECUTABLE=claude"}
		}},
		"present but not executable": {warn: true, prepare: func(t *testing.T, fixture *testHost) []string {
			executable(t, fixture.manager.defaultPath, "claude", 0o644)
			return []string{"TEST_EXECUTABLE=claude"}
		}},
		"absolute path": {prepare: func(t *testing.T, fixture *testHost) []string {
			return []string{"TEST_EXECUTABLE=" + filepath.Join(fixture.root, "anywhere", "claude")}
		}},
		"service.env PATH supplies it": {prepare: func(t *testing.T, fixture *testHost) []string {
			extra := filepath.Join(fixture.root, "extra-bin")
			executable(t, extra, "claude", 0o755)
			return []string{"TEST_EXECUTABLE=claude", "PATH=" + filepath.Join(fixture.root, "empty") + string(os.PathListSeparator) + extra}
		}},
		"service.env PATH replaces the unit PATH": {warn: true, prepare: func(t *testing.T, fixture *testHost) []string {
			executable(t, fixture.manager.defaultPath, "claude", 0o755)
			return []string{"TEST_EXECUTABLE=claude", "PATH=" + filepath.Join(fixture.root, "empty")}
		}},
		"relative path with a directory": {warn: true, prepare: func(t *testing.T, fixture *testHost) []string {
			return []string{"TEST_EXECUTABLE=bin/claude"}
		}},
		"no executable": {prepare: func(t *testing.T, fixture *testHost) []string { return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newTestHost(t)
			lines := append(scenario.prepare(t, fixture), testDataDirKey+"="+fixture.dataDir("alpha"))
			fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
			report, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: fixture.envFile(t, lines...)})
			if err != nil {
				t.Fatal(err)
			}
			warned := false
			for _, warning := range report.Warnings {
				if strings.Contains(warning, "TEST_EXECUTABLE") && strings.Contains(warning, "PATH") {
					warned = true
				}
			}
			if warned != scenario.warn {
				t.Fatalf("warnings = %v, want warning %v", report.Warnings, scenario.warn)
			}
		})
	}
}

func TestInstallIncludesManagerAdvisories(t *testing.T) {
	fixture := newTestHost(t)
	fixture.manager.advisories = []string{"lingering is off; run: loginctl enable-linger fixture"}
	report := installReady(t, fixture, "alpha")
	if len(report.Warnings) != 1 || report.Warnings[0] != fixture.manager.advisories[0] {
		t.Fatalf("warnings = %v", report.Warnings)
	}
}

func TestInstallPreparesPrivateLogFile(t *testing.T) {
	fixture := newTestHost(t)
	fixture.manager.logFile = filepath.Join(fixture.root, "logs", "node")
	installReady(t, fixture, "alpha")
	if info := mustExist(t, fixture.manager.LogFile("alpha")); info.Mode().Perm() != 0o600 || !info.Mode().IsRegular() {
		t.Fatalf("log file mode = %v", info.Mode())
	}
	if info := mustExist(t, filepath.Dir(fixture.manager.LogFile("alpha"))); info.Mode().Perm() != 0o700 {
		t.Fatalf("log directory mode = %v", info.Mode())
	}
}

func TestInstallTightensAnExistingServiceDirectory(t *testing.T) {
	fixture := newTestHost(t)
	if err := os.MkdirAll(fixture.ServiceDir("alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fixture.ServiceDir("alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	installReady(t, fixture, "alpha")
	if info := mustExist(t, fixture.ServiceDir("alpha")); info.Mode().Perm() != 0o700 {
		t.Fatalf("service directory mode = %v", info.Mode())
	}
}

func TestReinstallAfterUninstall(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	retained, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	mustNotExist(t, fixture.manager.UnitPath("alpha"))
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	report, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: fixture.EnvPath("alpha")})
	if err != nil || !report.Connected {
		t.Fatalf("reinstall from the retained service.env: %v", err)
	}
	again, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil || !bytes.Equal(retained, again) {
		t.Fatal("reinstalling from the retained service.env changed it")
	}
	if _, err := fixture.Uninstall(context.Background(), UninstallOptions{Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	replacement := fixture.envFile(t, "REPLACED=1", testDataDirKey+"="+fixture.dataDir("alpha"))
	if _, err := fixture.Install(context.Background(), InstallOptions{Name: "alpha", EnvFile: replacement}); err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(replacement)
	got, err := os.ReadFile(fixture.EnvPath("alpha"))
	if err != nil || !bytes.Equal(want, got) {
		t.Fatal("a reinstall with a new env file kept the old service.env")
	}
	if fixture.manager.count("start alpha") != 3 {
		t.Fatalf("manager calls = %v", fixture.manager.recorded())
	}
}

func TestUnsupportedPlatformRejectsEveryOperation(t *testing.T) {
	fixture := newTestHost(t)
	source := fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha"))
	fixture.Host.Manager = nil
	ctx := context.Background()
	_, installErr := fixture.Install(ctx, InstallOptions{Name: "alpha", EnvFile: source})
	_, uninstallErr := fixture.Uninstall(ctx, UninstallOptions{Name: "alpha", PurgeEnv: true})
	_, statusErr := fixture.Status(ctx, "alpha")
	_, listErr := fixture.StatusAll(ctx)
	_, runErr := fixture.OpenRun("alpha")
	for label, err := range map[string]error{
		"install": installErr, "uninstall": uninstallErr, "restart": fixture.Restart(ctx, "alpha"),
		"status": statusErr, "status all": listErr, "run": runErr,
	} {
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("%s on an unsupported platform = %v", label, err)
		}
	}
	mustNotExist(t, fixture.ConfigDir)
}

func TestInstallHonorsCancellationWhileWaiting(t *testing.T) {
	fixture := newTestHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	fixture.manager.onStart = func(string) { cancel() }
	fixture.StartTimeout = time.Hour
	_, err := fixture.Install(ctx, InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) {
		t.Fatalf("a cancelled install did not fail: %v", err)
	}
	assertRolledBack(t, fixture, "alpha")
}

func TestFailedInstallStillReportsTheExecutableWarning(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseExited)
	report, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, "TEST_EXECUTABLE=claude", testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if !errors.Is(err, ErrStartFailed) {
		t.Fatalf("install error = %v", err)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "TEST_EXECUTABLE") || !strings.Contains(report.Warnings[0], "PATH") {
		t.Fatalf("a failed install dropped the warning that explains it: %v", report.Warnings)
	}
	fixture.manager.startErr = errors.New("bootstrap failed")
	report, err = fixture.Install(context.Background(), InstallOptions{
		Name: "beta", EnvFile: fixture.envFile(t, "TEST_EXECUTABLE=claude", testDataDirKey+"="+fixture.dataDir("beta")),
	})
	if !errors.Is(err, ErrStartFailed) || len(report.Warnings) != 1 {
		t.Fatalf("a failed start dropped the warning: %v %v", report.Warnings, err)
	}
}
