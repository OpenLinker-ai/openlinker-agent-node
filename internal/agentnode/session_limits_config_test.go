package agentnode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

var resourceSettings = []string{
	"SESSION_MAX_FILE_MB", "SESSION_MAX_DISK_MB", "SESSION_MAX_MEMORY_MB",
	"SESSION_MAX_PROCESSES", "SESSION_MIN_FREE_DISK_MB", "SESSION_RETENTION_DAYS",
}

func loadedSessionConfig(t *testing.T, env Env) sessionsandbox.Config {
	t.Helper()
	node, err := NewFromEnvMap(env)
	if err != nil {
		t.Fatal(err)
	}
	switch a := node.Adapter.(type) {
	case *CodexAdapter:
		return a.native().Config.SessionIsolation
	case *NativeAdapter:
		return a.Config.SessionIsolation
	}
	t.Fatalf("unexpected adapter %T", node.Adapter)
	return sessionsandbox.Config{}
}

func withPhysicalMemory(t *testing.T, bytes uint64, err error) {
	t.Helper()
	previous := physicalMemory
	physicalMemory = func() (uint64, error) { return bytes, err }
	t.Cleanup(func() { physicalMemory = previous })
}

func TestNativeIsolationAppliesResourceDefaults(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "acp"} {
		for _, test := range []struct {
			physical uint64
			err      error
			memory   uint64
		}{
			{physical: 64 << 30, memory: 8 << 30},
			{physical: 6 << 30, memory: 3 << 30},
			{physical: 2 << 30, memory: 1 << 30},
			{physical: 1000 << 20, memory: 1 << 30},
			{err: errors.New("unknown"), memory: 8 << 30},
		} {
			withPhysicalMemory(t, test.physical, test.err)
			got := loadedSessionConfig(t, defaultIsolationEnv(t, provider))
			want := sessionsandbox.Limits{
				MaxFileBytes: 2 << 30, MaxDiskBytes: 10 << 30, MaxMemoryBytes: test.memory,
				MinFreeDiskBytes: 1 << 30, MaxProcesses: 512,
			}
			if got.Limits != want || got.Retention != 30*24*time.Hour {
				t.Fatalf("%s: limits %+v retention %s", provider, got.Limits, got.Retention)
			}
		}
	}
}

func TestNativeIsolationAcceptsResourceOverrides(t *testing.T) {
	env := defaultIsolationEnv(t, "codex")
	for index, name := range resourceSettings {
		env["OPENLINKER_AGENT_NODE_"+name] = []string{"11", "12", "13", "14", "15", "16"}[index]
	}
	got := loadedSessionConfig(t, env)
	want := sessionsandbox.Limits{
		MaxFileBytes: 11 << 20, MaxDiskBytes: 12 << 20, MaxMemoryBytes: 13 << 20, MaxProcesses: 14, MinFreeDiskBytes: 15 << 20,
	}
	if got.Limits != want || got.Retention != 16*24*time.Hour {
		t.Fatalf("limits %+v retention %s", got.Limits, got.Retention)
	}
	for _, name := range resourceSettings {
		env["OPENLINKER_AGENT_NODE_"+name] = "0"
	}
	if got := loadedSessionConfig(t, env); got.Limits != (sessionsandbox.Limits{}) || got.Retention != 0 {
		t.Fatalf("zero did not turn the limits off: %+v %s", got.Limits, got.Retention)
	}
}

func TestNativeIsolationRejectsInvalidResourceValues(t *testing.T) {
	for _, name := range resourceSettings {
		for _, value := range []string{"-1", "1.5", "private-typo", "9223372036854775807"} {
			env := defaultIsolationEnv(t, "claude")
			env["OPENLINKER_AGENT_NODE_"+name] = value
			_, err := NewFromEnvMap(env)
			if err == nil || !strings.Contains(err.Error(), "OPENLINKER_AGENT_NODE_"+name) || strings.Contains(err.Error(), value) {
				t.Fatalf("%s=%s: %v", name, value, err)
			}
		}
	}
}

func TestResourceSettingsRequireNativeIsolation(t *testing.T) {
	for _, base := range []Env{
		{"OPENLINKER_AGENT_NODE_ADAPTER": "codex", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off"},
		{"OPENLINKER_AGENT_NODE_ADAPTER": "claude", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off"},
		{"OPENLINKER_AGENT_NODE_ADAPTER": "acp", "OPENLINKER_AGENT_NODE_ACP_AGENT": "gemini", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off"},
		{"OPENLINKER_AGENT_NODE_ADAPTER": "http"}, {"OPENLINKER_AGENT_NODE_ADAPTER": "command"}, {"OPENLINKER_AGENT_NODE_ADAPTER": "a2a"},
	} {
		for _, name := range resourceSettings {
			for _, value := range []string{"0", "5"} {
				env := Env{"OPENLINKER_AGENT_NODE_" + name: value}
				for key, setting := range base {
					env[key] = setting
				}
				_, err := NewFromEnvMap(env)
				if err == nil || !strings.Contains(err.Error(), "OPENLINKER_AGENT_NODE_"+name+" requires OPENLINKER_AGENT_NODE_SESSION_ISOLATION=native") {
					t.Fatalf("%v: %v", env, err)
				}
			}
		}
	}
}

func TestConfigurationReportListsResourceLimits(t *testing.T) {
	withPhysicalMemory(t, 64<<30, nil)
	node, err := NewFromEnvMap(defaultIsolationEnv(t, "claude"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(node.ConfigurationReport())
	if err != nil {
		t.Fatal(err)
	}
	want := `"session_limits":{"max_file_mb":2048,"max_disk_mb":10240,"max_memory_mb":8192,"max_processes":512,"min_free_disk_mb":1024,"retention_days":30}`
	if !strings.Contains(string(raw), want) {
		t.Fatalf("report %s", raw)
	}
	off, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": "claude", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, err = json.Marshal(off.ConfigurationReport()); err != nil || strings.Contains(string(raw), "session_limits") {
		t.Fatalf("report without isolation: %s %v", raw, err)
	}
}

func TestOnlyIsolatedAdaptersReportSessionIsolation(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "acp"} {
		env := defaultIsolationEnv(t, provider)
		for _, isolated := range []bool{true, false} {
			if !isolated {
				env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = "off"
			}
			node, err := NewFromEnvMap(env)
			if err != nil {
				t.Fatal(err)
			}
			features := node.Adapter.(interface{ RuntimeFeatures() []string }).RuntimeFeatures()
			if slices.Contains(features, "session_isolation.v1") != isolated {
				t.Fatalf("%s isolated=%v features %v", provider, isolated, features)
			}
		}
	}
}

func TestNativeAdaptersRemoveExpiredSessions(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "acp"} {
		env := defaultIsolationEnv(t, provider)
		env["OPENLINKER_AGENT_NODE_SESSION_ROOT"] = filepath.Join(t.TempDir(), "sessions")
		node, err := NewFromEnvMap(env)
		if err != nil {
			t.Fatal(err)
		}
		config := loadedSessionConfig(t, env)
		session, err := sessionsandbox.OpenClient(t.Context(), config, "expired-conversation")
		if err != nil {
			t.Fatal(err)
		}
		workspace := session.Workspace()
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		control := filepath.Dir(filepath.Dir(workspace))
		old := time.Now().Add(-31 * 24 * time.Hour)
		if err := os.Chtimes(control, old, old); err != nil {
			t.Fatal(err)
		}
		report, err := node.Adapter.(sessionMaintainer).MaintainSessions(t.Context())
		if err != nil || report.Removed != 1 {
			t.Fatalf("%s: removed %d: %v", provider, report.Removed, err)
		}
		if _, err := os.Stat(control); !os.IsNotExist(err) {
			t.Fatalf("%s: expired session still exists: %v", provider, err)
		}
	}
}

func TestNodesWithTheSameSessionRootKeepTheirOwnRetention(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "acp"} {
		env := defaultIsolationEnv(t, provider)
		state := t.TempDir()
		load := func(name, days string) (sessionMaintainer, sessionsandbox.Config) {
			env["OPENLINKER_AGENT_NODE_DATA_DIR"] = filepath.Join(state, name)
			env["OPENLINKER_AGENT_NODE_SESSION_RETENTION_DAYS"] = days
			node, err := NewFromEnvMap(env)
			if err != nil {
				t.Fatal(err)
			}
			return node.Adapter.(sessionMaintainer), loadedSessionConfig(t, env)
		}
		maintain := func(by sessionMaintainer, removed int) {
			t.Helper()
			if report, err := by.MaintainSessions(t.Context()); err != nil || report.Removed != removed {
				t.Fatalf("%s: maintenance = %+v %v, want %d removed", provider, report, err, removed)
			}
		}
		_, forever := load("forever", "0")
		brief, _ := load("brief", "1")
		session, err := sessionsandbox.OpenClient(t.Context(), forever, "conversation")
		if err != nil {
			t.Fatal(err)
		}
		control := filepath.Dir(filepath.Dir(session.Workspace()))
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		leaveUnused := func() {
			t.Helper()
			old := time.Now().Add(-90 * 24 * time.Hour)
			if err := os.Chtimes(control, old, old); err != nil {
				t.Fatal(err)
			}
		}
		leaveUnused()
		maintain(brief, 0)
		changed, _ := load("forever", "2")
		maintain(changed, 0)
		leaveUnused()
		maintain(brief, 1)
		if _, err := os.Stat(control); !os.IsNotExist(err) {
			t.Fatalf("%s: the changed retention was not applied: %v", provider, err)
		}
	}
}

type maintainedAdapter struct {
	runs    atomic.Int32
	started chan struct{}
	ended   chan struct{}
	outcome func(context.Context, int32) (sessionsandbox.MaintenanceReport, error)
}

func (*maintainedAdapter) Run(context.Context, any, RunContext) (any, error) { return nil, nil }

func (a *maintainedAdapter) MaintainSessions(ctx context.Context) (sessionsandbox.MaintenanceReport, error) {
	run := a.runs.Add(1)
	if run == 1 {
		close(a.started)
	}
	return a.outcome(ctx, run)
}

func TestNodeMaintainsSessionsInTheBackground(t *testing.T) {
	previous := sessionMaintenanceInterval
	sessionMaintenanceInterval = 20 * time.Millisecond
	t.Cleanup(func() { sessionMaintenanceInterval = previous })
	var output bytes.Buffer
	adapter := &maintainedAdapter{started: make(chan struct{}), outcome: func(_ context.Context, run int32) (sessionsandbox.MaintenanceReport, error) {
		switch run {
		case 1:
			return sessionsandbox.MaintenanceReport{}, errors.New("synthetic maintenance failure")
		case 2:
			return sessionsandbox.MaintenanceReport{Removed: 3, Unrecorded: 14}, nil
		}
		return sessionsandbox.MaintenanceReport{Unrecorded: 14}, nil
	}}
	node := &Node{Adapter: adapter, Logger: log.New(&output, "", 0)}
	ctx, cancel := context.WithCancel(t.Context())
	finished := node.maintainSessions(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for adapter.runs.Load() < 4 {
		if time.Now().After(deadline) {
			t.Fatal("maintenance did not repeat")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenance did not stop with the node")
	}
	for _, line := range []string{"synthetic maintenance failure", "removed 3 expired session", "kept 14 stored sessions without a complete retention record", "docs/native-session-isolation.md"} {
		if strings.Count(output.String(), line) != 1 {
			t.Fatalf("log does not mention %q exactly once:\n%s", line, output.String())
		}
	}
}

func TestNodeStopWaitsForRunningMaintenance(t *testing.T) {
	adapter := &maintainedAdapter{started: make(chan struct{}), ended: make(chan struct{})}
	adapter.outcome = func(ctx context.Context, _ int32) (sessionsandbox.MaintenanceReport, error) {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		close(adapter.ended)
		return sessionsandbox.MaintenanceReport{}, ctx.Err()
	}
	var output bytes.Buffer
	node := &Node{Adapter: adapter, Logger: log.New(&output, "", 0), OpenLinkerURL: "http://127.0.0.1:1", DataDir: filepath.Join(t.TempDir(), "state")}
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- node.Start(ctx) }()
	select {
	case <-adapter.started:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenance did not start with the node")
	}
	cancel()
	select {
	case <-result:
	case <-time.After(15 * time.Second):
		t.Fatal("node did not stop")
	}
	select {
	case <-adapter.ended:
	default:
		t.Fatal("Start returned while session files were still being removed")
	}
	if strings.Contains(output.String(), "maintenance failed") {
		t.Fatalf("an ordinary stop was logged as a failure: %s", output.String())
	}
}

func TestNodeWithoutStoredSessionsNeedsNoMaintenance(t *testing.T) {
	node := &Node{Adapter: AdapterFunc(func(context.Context, any, RunContext) (any, error) { return nil, nil })}
	select {
	case <-node.maintainSessions(t.Context()):
	case <-time.After(time.Second):
		t.Fatal("an adapter without sessions started maintenance")
	}
}
