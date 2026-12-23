package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const (
	serviceAcceptanceVariable = "OPENLINKER_TEST_SERVICE_ACCEPTANCE"
	serviceAcceptanceOptIn    = "install-real-user-service"
)

type acceptanceDriver interface {
	service(args ...string) (stdout, stderr string, err error)
	logs(name string) string
}

type sandboxDriver struct{ sandbox *serviceSandbox }

func (driver sandboxDriver) service(args ...string) (string, string, error) {
	return driver.sandbox.command(args...)
}

func (driver sandboxDriver) logs(name string) string { return driver.sandbox.logs(name) }

type installedDriver struct {
	t      *testing.T
	binary string
}

func (driver installedDriver) service(args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, driver.binary, append([]string{"service"}, args...)...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	return stdout.String(), stderr.String(), err
}

func (driver installedDriver) logs(name string) string {
	stdout, _, err := driver.service("status", "--name", name, "--json")
	if err != nil {
		return ""
	}
	var status struct {
		LogLocation string `json:"log_location"`
	}
	if json.Unmarshal([]byte(stdout), &status) != nil {
		return ""
	}
	if raw, err := os.ReadFile(status.LogLocation); err == nil {
		return string(raw)
	}
	if strings.HasPrefix(status.LogLocation, "journalctl ") {
		fields := strings.Fields(status.LogLocation)
		raw, _ := exec.Command(fields[0], append(fields[1:], "--no-pager", "-n", "200")...).CombinedOutput()
		return string(raw)
	}
	return status.LogLocation
}

type modelFixture struct {
	server      *httptest.Server
	calls       atomic.Int32
	active      atomic.Int32
	peak        atomic.Int32
	mu          sync.Mutex
	hold        chan struct{}
	entered     chan struct{}
	releaseHeld func()
	plainJSON   bool
}

func newModelFixture(t *testing.T) *modelFixture {
	t.Helper()
	fixture := &modelFixture{}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method != http.MethodPost || strings.Contains(r.URL.Path, "count_tokens") {
			fmt.Fprint(w, `{"models":[],"input_tokens":20}`)
			return
		}
		call := fixture.calls.Add(1)
		current := fixture.active.Add(1)
		defer fixture.active.Add(-1)
		for previous := fixture.peak.Load(); current > previous && !fixture.peak.CompareAndSwap(previous, current); previous = fixture.peak.Load() {
		}
		fixture.mu.Lock()
		hold, entered := fixture.hold, fixture.entered
		fixture.hold, fixture.entered = nil, nil
		fixture.mu.Unlock()
		if hold != nil {
			close(entered)
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		if fixture.plainJSON {
			serviceWriteJSON(w, http.StatusOK, map[string]any{"output": map[string]any{"text": "service fixture complete"}})
			return
		}
		providertest.ClaudeFixtureEvents(w, int(call), map[string]any{"type": "text", "text": "service fixture complete"}, false)
	}))
	t.Cleanup(func() {
		fixture.release()
		fixture.server.Close()
	})
	return fixture
}

func (fixture *modelFixture) holdNext() <-chan struct{} {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	hold := make(chan struct{})
	fixture.hold, fixture.entered = hold, make(chan struct{})
	fixture.releaseHeld = sync.OnceFunc(func() { close(hold) })
	return fixture.entered
}

func (fixture *modelFixture) release() {
	fixture.mu.Lock()
	release := fixture.releaseHeld
	fixture.mu.Unlock()
	if release != nil {
		release()
	}
}

func nativeRun(index int, session string) serviceTestRun {
	run := serviceRun(index)
	run.Input = map[string]any{"text": "Reply with the fixture answer."}
	run.Metadata = map[string]any{
		"_openlinker_runtime_authority": map[string]any{"principal_scope_id": "service-acceptance-principal", "source": "core"},
		"conversation":                  map[string]any{"source": "core", "session_key": session, "current_run_id": run.RunID},
	}
	return run
}

type acceptanceInputs struct {
	claude  string
	sandbox string
	path    string
}

func (inputs acceptanceInputs) native() bool {
	return inputs.claude != ""
}

func (inputs acceptanceInputs) adapterLines(model *modelFixture, loginHome, sessionRoot string, waitEvent bool) []string {
	if !inputs.native() {
		return []string{
			"OPENLINKER_AGENT_NODE_ADAPTER=http",
			"OPENLINKER_AGENT_NODE_HTTP_URL=" + model.server.URL,
			"OPENLINKER_AGENT_NODE_HELPER=false",
		}
	}
	lines := []string{
		"OPENLINKER_AGENT_NODE_ADAPTER=claude",
		"OPENLINKER_AGENT_NODE_CLAUDE_BIN=" + inputs.claude,
		"OPENLINKER_AGENT_NODE_CLAUDE_MODEL=claude-sonnet-4-6",
		"OPENLINKER_AGENT_NODE_SESSION_ROOT=" + sessionRoot,
		"OPENLINKER_AGENT_NODE_SESSION_SANDBOX_BIN=" + inputs.sandbox,
		"OPENLINKER_AGENT_NODE_TIMEOUT_MS=120000",
		"HOME=" + loginHome,
		"PATH=" + inputs.path,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(loginHome, ".claude"),
		"ANTHROPIC_BASE_URL=" + model.server.URL,
		"ANTHROPIC_API_KEY=synthetic-service-acceptance-key",
		"NO_PROXY=127.0.0.1,localhost,::1",
	}
	if waitEvent {
		lines = append(lines, "OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT=true")
	}
	return lines
}

func requireAcceptanceInputs(t *testing.T) acceptanceInputs {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	if os.Geteuid() == 0 {
		t.Skip("service acceptance must run as a non-root user")
	}
	inputs := acceptanceInputs{
		claude:  os.Getenv("OPENLINKER_TEST_NATIVE_CLAUDE_BIN"),
		sandbox: os.Getenv("OPENLINKER_TEST_NATIVE_SANDBOX_BIN"),
	}
	if inputs.claude == "" || inputs.sandbox == "" {
		t.Skip("set OPENLINKER_TEST_NATIVE_CLAUDE_BIN and OPENLINKER_TEST_NATIVE_SANDBOX_BIN to the pinned official client and sandbox runtime")
	}
	directories := []string{}
	for _, tool := range []string{"node", "rg"} {
		resolved, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("%s is required on PATH for the sandbox runtime: %v", tool, err)
		}
		directories = append(directories, filepath.Dir(resolved))
	}
	inputs.path = strings.Join(append(directories, serviceUnitPath), string(os.PathListSeparator))
	return inputs
}

type acceptanceInstance struct {
	name    string
	core    *serviceTestCore
	dataDir string
	envFile string
}

func runServiceAcceptance(t *testing.T, driver acceptanceDriver, inputs acceptanceInputs, prefix string) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loginHome := filepath.Join(root, "login-home")
	if err := os.MkdirAll(filepath.Join(loginHome, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	model := newModelFixture(t)
	model.plainJSON = !inputs.native()
	names := []string{prefix + "-a", prefix + "-b", prefix + "-c", prefix + "-d"}
	t.Cleanup(func() {
		for _, name := range names {
			_, _, _ = driver.service("uninstall", "--name", name, "--purge-env")
		}
	})
	instance := func(index int, waitEvent bool) acceptanceInstance {
		name := names[index]
		core := newServiceTestCore(t)
		dataDir := filepath.Join(root, "runtime", name)
		lines := []string{
			"OPENLINKER_URL=" + core.server.URL,
			"OPENLINKER_AGENT_ID=" + serviceTestAgentID,
			"OPENLINKER_AGENT_TOKEN=" + serviceTestToken + "-" + name,
			"OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir,
			"OPENLINKER_AGENT_NODE_TRANSPORT=pull",
			"OPENLINKER_AGENT_NODE_CAPACITY=1",
			"OPENLINKER_AGENT_NODE_CLAIM_WAIT_SECONDS=1",
			"OPENLINKER_AGENT_NODE_COMMAND_WAIT_SECONDS=1",
		}
		lines = append(lines, inputs.adapterLines(model, loginHome, filepath.Join(root, "sessions", name), waitEvent)...)
		envFile := filepath.Join(root, name+".env")
		if err := os.WriteFile(envFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return acceptanceInstance{name: name, core: core, dataDir: dataDir, envFile: envFile}
	}
	status := func(name string) serviceStatusJSON {
		t.Helper()
		stdout, stderr, err := driver.service("status", "--name", name, "--json")
		if err != nil {
			t.Fatalf("status %s: %v %s", name, err, stderr)
		}
		var parsed serviceStatusJSON
		if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
			t.Fatalf("status %s output %q: %v", name, stdout, err)
		}
		return parsed
	}
	unitPath := func(name string) string {
		stdout, _, _ := driver.service("status", "--name", name, "--json")
		var parsed struct {
			UnitPath string `json:"unit_path"`
		}
		_ = json.Unmarshal([]byte(stdout), &parsed)
		return parsed.UnitPath
	}
	install := func(target acceptanceInstance) {
		t.Helper()
		stdout, stderr, err := driver.service("install", "--name", target.name, "--env-file", target.envFile)
		if err != nil || !strings.Contains(stdout, "connected to the platform") || strings.Contains(stdout, "not connected") {
			t.Fatalf("install %s: %v\nstdout: %s\nstderr: %s\nlogs: %s", target.name, err, stdout, stderr, driver.logs(target.name))
		}
	}
	waitResult := func(target acceptanceInstance, count int) {
		t.Helper()
		serviceEventually(t, 3*time.Minute, fmt.Sprintf("result %d of %s", count, target.name), func() bool {
			return len(target.core.snapshot().results) >= count
		})
		result := target.core.snapshot().results[count-1]
		encoded, _ := json.Marshal(result.Output)
		if result.Status != "success" || !strings.Contains(string(encoded), "service fixture complete") {
			t.Fatalf("%s Run result = %s %s\nlogs: %s", target.name, result.Status, encoded, driver.logs(target.name))
		}
	}

	first := instance(0, false)
	install(first)
	first.core.enqueue(nativeRun(1, "session-a"))
	waitResult(first, 1)
	if model.calls.Load() == 0 {
		t.Fatal("the service never reached the model fixture through the provider client")
	}
	running := status(first.name)
	if !running.Installed || !running.Active || !running.Connected || running.PID == 0 || running.LogLocation == "" || !strings.Contains(running.Note, "one Run at a time") {
		t.Fatalf("status = %#v", running)
	}
	worker := first.core.snapshot().hellos[0].WorkerID

	if err := killProcess(running.PID); err != nil {
		t.Fatal(err)
	}
	serviceEventually(t, 2*time.Minute, "automatic recovery after the process was killed", func() bool {
		current := status(first.name)
		return current.Connected && current.PID != 0 && current.PID != running.PID
	})
	hellos := first.core.snapshot().hellos
	if recovered := hellos[len(hellos)-1]; recovered.WorkerID != worker {
		t.Fatalf("the recovered service lost its Worker identity: %s -> %s", worker, recovered.WorkerID)
	}

	second := instance(1, true)
	install(second)
	if inputs.native() {
		assertSharedLoginRunsSerially(t, driver, model, first, second, loginHome, root, waitResult)
	} else {
		second.core.enqueue(nativeRun(3, "session-b"))
		waitResult(second, 1)
	}

	conflict := instance(2, false)
	raw, err := os.ReadFile(conflict.envFile)
	if err != nil {
		t.Fatal(err)
	}
	conflicting := strings.Replace(string(raw), "OPENLINKER_AGENT_NODE_DATA_DIR="+conflict.dataDir, "OPENLINKER_AGENT_NODE_DATA_DIR="+first.dataDir, 1)
	if err := os.WriteFile(conflict.envFile, []byte(conflicting), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := driver.service("install", "--name", conflict.name, "--env-file", conflict.envFile); err == nil || !strings.Contains(stderr+err.Error(), first.name) {
		t.Fatalf("a second instance on the same data directory was installed: %v %s", err, stderr)
	}

	held := instance(3, false)
	holder, err := openlinker.OpenFileRuntimeStore(held.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	heldIdentity := holder.Identity()
	_, stderr, err := driver.service("install", "--name", held.name, "--env-file", held.envFile)
	if err == nil || !strings.Contains(stderr+err.Error(), "in use") {
		_ = holder.Close()
		t.Fatalf("install against a held data directory: %v %s", err, stderr)
	}
	rolledBack := status(held.name)
	if rolledBack.Installed || rolledBack.Active || rolledBack.EnvPath == "" {
		_ = holder.Close()
		t.Fatalf("status after the rollback = %#v", rolledBack)
	}
	if _, err := os.Stat(unitPath(held.name)); !errors.Is(err, os.ErrNotExist) {
		_ = holder.Close()
		t.Fatalf("the unit survived the rollback: %v", err)
	}
	if info, err := os.Stat(rolledBack.EnvPath); err != nil || info.Mode().Perm() != 0o600 {
		_ = holder.Close()
		t.Fatalf("service.env after the rollback: %v", err)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	if identity, _ := reopenStore(t, held.dataDir); identity.WorkerID != heldIdentity.WorkerID {
		t.Fatal("the rolled back install changed the held data directory")
	}

	for _, target := range []acceptanceInstance{first, second} {
		before := status(target.name)
		unit := unitPath(target.name)
		if _, _, err := driver.service("uninstall", "--name", target.name); err != nil {
			t.Fatalf("uninstall %s: %v", target.name, err)
		}
		if _, err := os.Stat(unit); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the unit of %s survived uninstall: %v", target.name, err)
		}
		if info, err := os.Stat(before.EnvPath); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("service.env of %s was not retained: %v", target.name, err)
		}
		if after := status(target.name); after.Installed || after.Active {
			t.Fatalf("status of %s after uninstall = %#v", target.name, after)
		}
		workerID := target.core.snapshot().hellos[0].WorkerID
		if identity, spool := reopenStore(t, target.dataDir); identity.WorkerID != workerID || !spool.Empty {
			t.Fatalf("data directory of %s after uninstall: %#v %#v", target.name, identity, spool)
		}
		if _, _, err := driver.service("uninstall", "--name", target.name, "--purge-env"); err != nil {
			t.Fatalf("purge %s: %v", target.name, err)
		}
		if _, err := os.Stat(before.EnvPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("service.env of %s survived --purge-env: %v", target.name, err)
		}
		if identity, _ := reopenStore(t, target.dataDir); identity.WorkerID != workerID {
			t.Fatalf("--purge-env changed the data directory of %s", target.name)
		}
	}
}

func assertSharedLoginRunsSerially(t *testing.T, driver acceptanceDriver, model *modelFixture, first, second acceptanceInstance, loginHome, root string, waitResult func(acceptanceInstance, int)) {
	t.Helper()
	entered := model.holdNext()
	callsBefore := model.calls.Load()
	first.core.enqueue(nativeRun(2, "session-a"))
	select {
	case <-entered:
	case <-time.After(3 * time.Minute):
		t.Fatalf("the first instance did not reach the model\nlogs: %s", driver.logs(first.name))
	}
	second.core.enqueue(nativeRun(3, "session-b"))
	serviceEventually(t, 2*time.Minute, "the second instance waiting for the shared login directory", func() bool {
		waiting, phase := false, false
		for _, event := range second.core.snapshot().events {
			if event.EventType == "run.message.delta" && strings.Contains(event.Payload, "host-auth serial policy") {
				waiting = true
			}
			if event.EventType == "run.status.changed" && strings.Contains(event.Payload, `"phase":"provider_waiting_host_lock"`) {
				phase = true
			}
		}
		return waiting && phase
	})
	if model.calls.Load() != callsBefore+1 || model.active.Load() != 1 {
		t.Fatalf("the waiting instance reached the model: calls=%d active=%d", model.calls.Load()-callsBefore, model.active.Load())
	}
	for _, event := range second.core.snapshot().events {
		if event.EventType == "run.status.changed" && strings.Contains(event.Payload, "provider_waiting_host_lock") &&
			(strings.Contains(event.Payload, loginHome) || strings.Contains(event.Payload, root)) {
			t.Fatalf("the wait status event carries a path: %s", event.Payload)
		}
	}
	for _, event := range first.core.snapshot().events {
		if strings.Contains(event.Payload, "provider_waiting_host_lock") {
			t.Fatalf("an instance without the opt-in emitted the wait status event: %s", event.Payload)
		}
	}
	model.release()
	waitResult(first, 2)
	waitResult(second, 1)
	if model.peak.Load() != 1 {
		t.Fatalf("instances that share a login directory overlapped: peak=%d", model.peak.Load())
	}
}

func TestServiceScenarioThroughFakeManagerWithHTTPBackend(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	if testing.Short() {
		t.Skip("builds the Agent Node binary")
	}
	binary := buildTransportFixture(t, "agent-node", ".")
	sandbox := newServiceSandbox(t, binary)
	runServiceAcceptance(t, sandboxDriver{sandbox: sandbox}, acceptanceInputs{}, "plain")
}

func TestServiceNativeProviderThroughFakeManager(t *testing.T) {
	inputs := requireAcceptanceInputs(t)
	binary := buildTransportFixture(t, "agent-node", ".")
	sandbox := newServiceSandbox(t, binary)
	sandbox.host.StartTimeout = 90 * time.Second
	runServiceAcceptance(t, sandboxDriver{sandbox: sandbox}, inputs, "fake")
}

func requireRealServiceOptIn(t *testing.T) {
	t.Helper()
	if os.Getenv("CI") != "true" || os.Getenv(serviceAcceptanceVariable) != serviceAcceptanceOptIn {
		t.Skip("this test installs a real user service; it runs only where CI=true and " + serviceAcceptanceVariable + "=" + serviceAcceptanceOptIn)
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	if os.Geteuid() == 0 {
		t.Fatal("service acceptance must run as a non-root user")
	}
}

func runInstalledServiceAcceptance(t *testing.T, inputs acceptanceInputs, prefix string) {
	binary := buildTransportFixture(t, "openlinker-agent-node", ".")
	stableDir := os.Getenv("RUNNER_TEMP")
	if stableDir == "" {
		t.Fatal("RUNNER_TEMP is required so the installed unit points at a binary outside the test directory")
	}
	stable := filepath.Join(stableDir, "openlinker-agent-node-service-acceptance-"+prefix)
	raw, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stable, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	runServiceAcceptance(t, installedDriver{t: t, binary: stable}, inputs, fmt.Sprintf("%s%d", prefix, os.Getpid()%100000))
}

func TestServiceAcceptance(t *testing.T) {
	requireRealServiceOptIn(t)
	runInstalledServiceAcceptance(t, requireAcceptanceInputs(t), "olaccept")
}

func TestServiceAcceptanceWithHTTPBackend(t *testing.T) {
	requireRealServiceOptIn(t)
	runInstalledServiceAcceptance(t, acceptanceInputs{}, "olplain")
}
