package servicehost

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedService(t *testing.T, fixture *testHost, name string, lines ...string) string {
	t.Helper()
	dir := fixture.ServiceDir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, EnvFileName), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOpenRunReadsEnvironmentAndConsumesStartRequestOnce(t *testing.T) {
	fixture := newTestHost(t)
	dir := seedService(t, fixture, "alpha", "OPENLINKER_URL=https://core.example", "PATH=/opt/tools/bin")
	id := strings.Repeat("a", 32)
	if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := fixture.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := first.Environment().Lookup("PATH"); !ok || value != "/opt/tools/bin" {
		t.Fatalf("environment PATH = %q %v", value, ok)
	}
	mustNotExist(t, filepath.Join(dir, startRequestName))
	first.Report(PhaseLocked, "")
	raw, err := os.ReadFile(filepath.Join(dir, markerName(id)))
	if err != nil {
		t.Fatal(err)
	}
	var written marker
	if err := json.Unmarshal(raw, &written); err != nil {
		t.Fatal(err)
	}
	if written.StartID != id || written.Phase != PhaseLocked || written.PID != os.Getpid() || written.UpdatedAt.IsZero() {
		t.Fatalf("marker = %#v", written)
	}
	if info := mustExist(t, filepath.Join(dir, markerName(id))); info.Mode().Perm() != 0o600 {
		t.Fatalf("marker mode = %v", info.Mode())
	}

	second, err := fixture.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, markerName(id))); err != nil {
		t.Fatal(err)
	}
	second.Report(PhaseLocked, "")
	second.Report(PhaseReady, "")
	for _, entry := range leftovers(t, dir) {
		if strings.HasPrefix(entry, "start-") {
			t.Fatalf("a later start wrote a marker for a consumed request: %s", entry)
		}
	}
	raw, err = os.ReadFile(filepath.Join(dir, statusFileName))
	if err != nil {
		t.Fatal(err)
	}
	var latest marker
	if err := json.Unmarshal(raw, &latest); err != nil {
		t.Fatal(err)
	}
	if latest.Phase != PhaseReady || latest.PID != os.Getpid() || latest.StartID != "" {
		t.Fatalf("status file = %#v", latest)
	}
	if info := mustExist(t, filepath.Join(dir, statusFileName)); info.Mode().Perm() != 0o600 {
		t.Fatalf("status file mode = %v", info.Mode())
	}
}

func TestOpenRunRejectsMalformedStartRequest(t *testing.T) {
	fixture := newTestHost(t)
	dir := seedService(t, fixture, "alpha", "OPENLINKER_URL=https://core.example")
	for _, content := range []string{"", "short\n", "../../escape\n", strings.Repeat("g", 32) + "\n", strings.Repeat("a", 64) + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		run, err := fixture.OpenRun("alpha")
		if err != nil {
			t.Fatal(err)
		}
		run.Report(PhaseLocked, "")
		for _, entry := range leftovers(t, dir) {
			if strings.HasPrefix(entry, "start-") {
				t.Fatalf("malformed request %q produced %s", content, entry)
			}
		}
		mustNotExist(t, filepath.Join(dir, startRequestName))
	}
}

func TestOpenRunRequiresServiceEnv(t *testing.T) {
	fixture := newTestHost(t)
	if _, err := fixture.OpenRun("alpha"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("run without service.env = %v", err)
	}
	if _, err := fixture.OpenRun("../escape"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("run with an invalid name = %v", err)
	}
	mustNotExist(t, fixture.ConfigDir)
	seedService(t, fixture, "alpha", "broken line "+tokenCanary)
	if _, err := fixture.OpenRun("alpha"); err == nil || strings.Contains(err.Error(), tokenCanary) {
		t.Fatalf("malformed service.env = %v", err)
	}
}

func TestRunReportsExitReasonForStatus(t *testing.T) {
	fixture := newTestHost(t)
	dir := seedService(t, fixture, "alpha", "OPENLINKER_URL=https://core.example")
	run, err := fixture.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	run.Report(PhaseExited, "configuration: OPENLINKER_AGENT_NODE_CAPACITY must be a non-negative integer")
	raw, err := os.ReadFile(filepath.Join(dir, statusFileName))
	if err != nil {
		t.Fatal(err)
	}
	var latest marker
	if err := json.Unmarshal(raw, &latest); err != nil {
		t.Fatal(err)
	}
	if latest.Phase != PhaseExited || !strings.Contains(latest.Reason, "OPENLINKER_AGENT_NODE_CAPACITY") {
		t.Fatalf("status file = %#v", latest)
	}
}

func TestRequireAbsoluteDataDir(t *testing.T) {
	for _, value := range []string{"", "relative", "./relative", "~/data"} {
		if err := RequireAbsoluteDataDir(testDataDirKey, value); !errors.Is(err, ErrDataDirNotAbsolute) {
			t.Fatalf("%q accepted: %v", value, err)
		}
	}
	if err := RequireAbsoluteDataDir(testDataDirKey, filepath.Join(t.TempDir(), "data")); err != nil {
		t.Fatal(err)
	}
}
