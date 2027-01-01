package servicehost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const diagnosticCanary = "sk-synthetic-secret-looking-canary"

func TestPersistedReasonsComeFromAFixedSet(t *testing.T) {
	fixture := newTestHost(t)
	dir := seedService(t, fixture, "alpha", "OPENLINKER_URL=https://core.example")
	id := strings.Repeat("a", 32)
	if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := fixture.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	run.Report(PhaseExited, Reason("invalid OPENLINKER_AGENT_NODE_HELPER="+diagnosticCanary))
	for _, file := range []string{statusFileName, markerName(id)} {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), diagnosticCanary) || strings.Contains(string(raw), "OPENLINKER_AGENT_NODE_HELPER") {
			t.Fatalf("%s holds raw error text: %s", file, raw)
		}
		var written marker
		if err := json.Unmarshal(raw, &written); err != nil || written.Reason != ReasonUnknown {
			t.Fatalf("%s reason = %q %v", file, written.Reason, err)
		}
	}
	for _, reason := range []Reason{
		ReasonStopped, ReasonConfigurationInvalid, ReasonDataDirNotAbsolute, ReasonDataDirInUse, ReasonDataDirUnavailable,
		ReasonEnvironmentRejected, ReasonStartFailed, ReasonShutdownTimeout, ReasonInstallIncomplete, ReasonUnknown,
	} {
		run.Report(PhaseExited, reason)
		latest, found := readMarkerFile(filepath.Join(dir, statusFileName))
		if !found || latest.Reason != reason || reason.Description() == "" || strings.ContainsAny(string(reason), " =/") {
			t.Fatalf("reason %q was not persisted as a fixed code: %#v", reason, latest)
		}
	}
}

func TestStatusNeverPrintsRawTextFromAMarker(t *testing.T) {
	fixture := newTestHost(t)
	installReady(t, fixture, "alpha")
	forged := `{"phase":"exited","pid":1,"reason":"token ` + diagnosticCanary + `","updated_at":"2026-12-23T09:00:00Z"}`
	if err := os.WriteFile(filepath.Join(fixture.ServiceDir("alpha"), statusFileName), []byte(forged), 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := fixture.Status(context.Background(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(status)
	if strings.Contains(string(encoded), diagnosticCanary) || status.LastExitReason != ReasonUnknown.Description() {
		t.Fatalf("status surfaced marker text: %s", encoded)
	}
	run, err := fixture.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	run.Report(PhaseExited, ReasonDataDirInUse)
	if status, err = fixture.Status(context.Background(), "alpha"); err != nil || status.LastExitReason != "the data directory is in use by another process" {
		t.Fatalf("status reason = %q %v", status.LastExitReason, err)
	}
}

func TestExecutableWarningNamesTheSettingNotItsValue(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	report, err := fixture.Install(context.Background(), InstallOptions{
		Name: "alpha",
		EnvFile: fixture.envFile(t, "TEST_EXECUTABLE="+diagnosticCanary, "PATH=/opt/"+diagnosticCanary+"/bin",
			testDataDirKey+"="+fixture.dataDir("alpha")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "TEST_EXECUTABLE") || !strings.Contains(report.Warnings[0], "PATH") {
		t.Fatalf("warnings = %v", report.Warnings)
	}
	if strings.Contains(report.Warnings[0], diagnosticCanary) || strings.Contains(report.Warnings[0], fixture.manager.DefaultPath()) {
		t.Fatalf("the warning prints a configured value: %s", report.Warnings[0])
	}
}
