package servicehost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallRejectsAServiceDirectoryThatIsNotAPlainDirectory(t *testing.T) {
	for kind, prepare := range map[string]func(t *testing.T, fixture *testHost) (victim string){
		"symbolic link": func(t *testing.T, fixture *testHost) string {
			victim := filepath.Join(fixture.root, "elsewhere")
			if err := os.MkdirAll(victim, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(victim, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(fixture.servicesRoot(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victim, fixture.ServiceDir("alpha")); err != nil {
				t.Fatal(err)
			}
			return victim
		},
		"regular file": func(t *testing.T, fixture *testHost) string {
			if err := os.MkdirAll(fixture.servicesRoot(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fixture.ServiceDir("alpha"), []byte("occupied"), 0o600); err != nil {
				t.Fatal(err)
			}
			return ""
		},
		"symbolic link as the services root": func(t *testing.T, fixture *testHost) string {
			victim := filepath.Join(fixture.root, "elsewhere")
			if err := os.MkdirAll(victim, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(fixture.servicesRoot()), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victim, fixture.servicesRoot()); err != nil {
				t.Fatal(err)
			}
			return victim
		},
	} {
		t.Run(kind, func(t *testing.T) {
			fixture := newTestHost(t)
			victim := prepare(t, fixture)
			fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
			_, err := fixture.installAlpha(t, context.Background())
			if !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("install into an unsafe service path = %v", err)
			}
			if len(fixture.manager.recorded()) != 0 {
				t.Fatalf("manager calls = %v", fixture.manager.recorded())
			}
			mustNotExist(t, fixture.manager.UnitPath("alpha"))
			if victim != "" {
				if entries := leftovers(t, victim); len(entries) != 0 {
					t.Fatalf("the link target was written to: %v", entries)
				}
				if info := mustExist(t, victim); info.Mode().Perm() != 0o755 {
					t.Fatalf("the link target was re-moded to %v", info.Mode())
				}
			}
			if _, err := fixture.Status(context.Background(), "alpha"); kind != "symbolic link as the services root" && !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("status of an unsafe service path = %v", err)
			}
		})
	}
}

func TestInstallFailsClosedOnASymlinkedSiblingInstance(t *testing.T) {
	fixture := newTestHost(t)
	shared := fixture.dataDir("shared")
	hidden := filepath.Join(fixture.root, "hidden-beta")
	if err := os.MkdirAll(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hidden, EnvFileName), []byte(testDataDirKey+"="+shared+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fixture.servicesRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hidden, fixture.ServiceDir("beta")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(fixture.manager.UnitPath("beta")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.manager.UnitPath("beta"), []byte("installed"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	_, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+shared),
	})
	if !errors.Is(err, ErrUnsafePath) || !strings.Contains(err.Error(), "beta") {
		t.Fatalf("a symlinked sibling was skipped in the data directory comparison: %v", err)
	}
	mustNotExist(t, fixture.manager.UnitPath("alpha"))
	if _, err := fixture.StatusAll(context.Background()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("the listing hid a symlinked instance: %v", err)
	}
}

func TestInstallFailsClosedWhenAnInstalledSiblingHasNoUsableDataDirectory(t *testing.T) {
	for label, line := range map[string]string{
		"missing":  "OTHER=1",
		"empty":    testDataDirKey + "=",
		"relative": testDataDirKey + "=relative/data",
	} {
		t.Run(label, func(t *testing.T) {
			fixture := newTestHost(t)
			installReady(t, fixture, "beta")
			if err := os.WriteFile(fixture.EnvPath("beta"), []byte(line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := fixture.installAlpha(t, context.Background())
			if err == nil || !strings.Contains(err.Error(), "beta") || !strings.Contains(err.Error(), testDataDirKey) {
				t.Fatalf("a sibling without a usable data directory was ignored: %v", err)
			}
			mustNotExist(t, fixture.manager.UnitPath("alpha"))
			mustNotExist(t, fixture.ServiceDir("alpha"))
		})
	}
}

func TestInstallTreatsAFilesystemErrorAsAnErrorNotAsAbsence(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	if err := os.Chmod(fixture.manager.unitDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(fixture.manager.unitDir, 0o700) })
	ctx := context.Background()
	_, err := fixture.Install(ctx, InstallOptions{Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("other"))})
	if err == nil || errors.Is(err, ErrAlreadyInstalled) || errors.Is(err, ErrStartFailed) {
		t.Fatalf("an unreadable unit directory was read as absence: %v", err)
	}
	_, err = fixture.Install(ctx, InstallOptions{Name: "beta", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha"))})
	if err == nil || errors.Is(err, ErrStartFailed) {
		t.Fatalf("an unreadable sibling unit was read as not installed: %v", err)
	}
	if _, err := fixture.Uninstall(ctx, UninstallOptions{Name: "alpha"}); err == nil {
		t.Fatal("uninstall treated an unreadable unit as already removed")
	}
	if _, err := fixture.Status(ctx, "alpha"); err == nil {
		t.Fatal("status treated an unreadable unit as not installed")
	}
	if fixture.manager.count("start") != 1 || fixture.manager.count("stop") != 0 {
		t.Fatalf("manager calls = %v", fixture.manager.recorded())
	}
}

func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "CaseProbe")
	if err := os.Mkdir(probe, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "caseprobe"))
	return err == nil
}

func TestInstallComparesOnlyMissingDirectoryNamesWithoutCase(t *testing.T) {
	fixture := newTestHost(t)
	parent := filepath.Join(fixture.root, "Data")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	install := func(name, dataDir string) error {
		fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
		_, err := fixture.Install(context.Background(), InstallOptions{Name: name, EnvFile: fixture.envFile(t, testDataDirKey+"="+dataDir)})
		return err
	}
	if err := install("beta", filepath.Join(parent, "runtime", "beta")); err != nil {
		t.Fatal(err)
	}
	insensitive := caseInsensitive(t, fixture.root)
	aliases := []string{filepath.Join(parent, "Runtime", "BETA"), filepath.Join(parent, "runtime", "Beta")}
	if insensitive {
		aliases = append(aliases, filepath.Join(fixture.root, "data", "runtime", "beta"), filepath.Join(fixture.root, "DATA", "RUNTIME", "BETA"))
	}
	for _, alias := range aliases {
		if err := install("alpha", alias); !errors.Is(err, ErrDataDirConflict) {
			t.Fatalf("the not yet existing %s was not compared without case with the data directory of beta: %v", alias, err)
		}
	}
	mustNotExist(t, filepath.Join(parent, "runtime"))
	if err := install("alpha", filepath.Join(parent, "runtime", "alpha")); err != nil {
		t.Fatalf("a different directory under the same parent was rejected: %v", err)
	}

	lower, upper := filepath.Join(fixture.root, "existing", "store"), filepath.Join(fixture.root, "existing", "STORE")
	if err := os.MkdirAll(lower, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := install("gamma", lower); err != nil {
		t.Fatal(err)
	}
	if insensitive {
		if err := install("delta", upper); !errors.Is(err, ErrDataDirConflict) {
			t.Fatalf("an existing directory reached through another case was not recognised by its identity: %v", err)
		}
		return
	}
	if err := os.MkdirAll(upper, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := install("delta", upper); err != nil {
		t.Fatalf("two existing directories that differ only by case on a case-sensitive filesystem are different directories: %v", err)
	}
}

func TestInstallForcesAnExistingLogFileToPrivateMode(t *testing.T) {
	fixture := newTestHost(t)
	fixture.manager.logFile = filepath.Join(fixture.root, "logs", "node")
	log := fixture.manager.LogFile("alpha")
	if err := os.MkdirAll(filepath.Dir(log), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte("earlier output\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(log, 0o644); err != nil {
		t.Fatal(err)
	}
	installReady(t, fixture, "alpha")
	if info := mustExist(t, log); info.Mode().Perm() != 0o600 {
		t.Fatalf("an existing log kept mode %v", info.Mode())
	}
	if raw, err := os.ReadFile(log); err != nil || string(raw) != "earlier output\n" {
		t.Fatalf("the existing log was not kept: %q %v", raw, err)
	}
}

func TestInstallRejectsALogPathThatIsNotAPlainFile(t *testing.T) {
	for kind, prepare := range map[string]func(t *testing.T, log string) (victim string){
		"symbolic link": func(t *testing.T, log string) string {
			victim := filepath.Join(filepath.Dir(filepath.Dir(log)), "victim")
			if err := os.WriteFile(victim, []byte("private"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(victim, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victim, log); err != nil {
				t.Fatal(err)
			}
			return victim
		},
		"directory": func(t *testing.T, log string) string {
			if err := os.Mkdir(log, 0o700); err != nil {
				t.Fatal(err)
			}
			return ""
		},
	} {
		t.Run(kind, func(t *testing.T) {
			fixture := newTestHost(t)
			fixture.manager.logFile = filepath.Join(fixture.root, "logs", "node")
			log := fixture.manager.LogFile("alpha")
			if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
				t.Fatal(err)
			}
			victim := prepare(t, log)
			fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
			_, err := fixture.installAlpha(t, context.Background())
			if !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("install with an unsafe log path = %v", err)
			}
			if fixture.manager.count("start") != 0 {
				t.Fatal("the service was started with an unsafe log path")
			}
			mustNotExist(t, fixture.manager.UnitPath("alpha"))
			mustNotExist(t, pendingPath(fixture, "alpha"))
			if victim != "" {
				if info := mustExist(t, victim); info.Mode().Perm() != 0o644 {
					t.Fatalf("the link target was re-moded to %v", info.Mode())
				}
			}
		})
	}
}
