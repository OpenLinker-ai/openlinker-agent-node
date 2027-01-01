package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/internal/servicehost"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const (
	serviceAcceptanceVariable = "OPENLINKER_TEST_SERVICE_ACCEPTANCE"
	serviceAcceptanceOptIn    = "install-real-user-service"
	serviceEvidenceVariable   = "OPENLINKER_TEST_SERVICE_EVIDENCE_DIR"
)

type managerJob struct {
	Registered bool   `json:"registered"`
	PID        int    `json:"pid"`
	Answer     string `json:"answer"`
}

type processInspection struct {
	PIDs     []int  `json:"pids"`
	ExitCode int    `json:"exit_code"`
	Answer   string `json:"answer"`
	Failure  string `json:"failure,omitempty"`
}

func inspectProcesses(answer string, code int) processInspection {
	inspection := processInspection{PIDs: []int{}, ExitCode: code, Answer: answer}
	switch code {
	case 0:
		for _, field := range strings.Fields(answer) {
			pid, err := strconv.Atoi(field)
			if err != nil || pid <= 0 {
				inspection.Failure = "the process listing is not a list of process ids"
				return inspection
			}
			inspection.PIDs = append(inspection.PIDs, pid)
		}
		if len(inspection.PIDs) == 0 {
			inspection.Failure = "the process listing reported a match without a process id"
		}
	case 1:
		if strings.TrimSpace(answer) != "" {
			inspection.Failure = "the process listing reported no match but printed output"
		}
	default:
		inspection.Failure = fmt.Sprintf("the process listing failed with exit status %d", code)
	}
	return inspection
}

type acceptanceDriver interface {
	service(args ...string) (stdout, stderr string, err error)
	logs(name string) string
	job(name, unitPath string) managerJob
	processes(name string) processInspection
	restartWindow() time.Duration
	describe() map[string]string
}

type sandboxDriver struct{ sandbox *serviceSandbox }

func (driver sandboxDriver) service(args ...string) (string, string, error) {
	return driver.sandbox.command(args...)
}

func (driver sandboxDriver) logs(name string) string { return driver.sandbox.logs(name) }

func (driver sandboxDriver) job(name, _ string) managerJob {
	state, err := driver.sandbox.manager.State(context.Background(), name)
	if err != nil {
		return managerJob{Registered: true, Answer: err.Error()}
	}
	return managerJob{Registered: state.Job != servicehost.JobStopped, PID: state.PID, Answer: state.Detail}
}

func (driver sandboxDriver) processes(name string) processInspection {
	if pid := driver.sandbox.manager.pid(name); pid != 0 {
		return inspectProcesses(strconv.Itoa(pid), 0)
	}
	return inspectProcesses("", 1)
}

func (driver sandboxDriver) restartWindow() time.Duration { return time.Second }

func (driver sandboxDriver) describe() map[string]string {
	return map[string]string{"service_manager": "in-process fake that runs the compiled service run"}
}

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

func commandAnswer(name string, args ...string) (string, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		code = -2
	}
	return strings.TrimSpace(string(raw)), code
}

func (driver installedDriver) job(_ string, unitPath string) managerJob {
	base := filepath.Base(unitPath)
	if runtime.GOOS == "darwin" {
		target := "gui/" + strconv.Itoa(os.Getuid()) + "/" + strings.TrimSuffix(base, ".plist")
		answer, code := commandAnswer("launchctl", "print", target)
		job := managerJob{Registered: code == 0, Answer: fmt.Sprintf("launchctl print exit %d: %s", code, firstLines(answer, 12))}
		if code != 0 && code != 113 {
			job.Registered = true
		}
		for _, line := range strings.Split(answer, "\n") {
			if value, found := strings.CutPrefix(strings.TrimSpace(line), "pid = "); found {
				job.PID, _ = strconv.Atoi(value)
			}
		}
		return job
	}
	answer, code := commandAnswer("systemctl", "--user", "show", base, "--property=LoadState,ActiveState,SubState,MainPID,UnitFileState")
	job := managerJob{Registered: true, Answer: fmt.Sprintf("systemctl show exit %d: %s", code, answer)}
	properties := map[string]string{}
	for _, line := range strings.Split(answer, "\n") {
		if key, value, found := strings.Cut(strings.TrimSpace(line), "="); found {
			properties[key] = value
		}
	}
	job.PID, _ = strconv.Atoi(properties["MainPID"])
	inactive := properties["ActiveState"] == "inactive" || properties["ActiveState"] == "failed"
	if code == 0 && properties["LoadState"] == "not-found" && inactive && job.PID == 0 {
		job.Registered = false
	}
	return job
}

func (driver installedDriver) processes(name string) processInspection {
	return inspectProcesses(commandAnswer("pgrep", "-f", "service run --name "+name+"$"))
}

func (driver installedDriver) restartWindow() time.Duration { return 15 * time.Second }

func (driver installedDriver) describe() map[string]string {
	details := map[string]string{}
	if runtime.GOOS == "darwin" {
		details["service_manager"] = "launchd"
		details["os_version"], _ = commandAnswer("sw_vers", "-productVersion")
	} else {
		details["service_manager"] = "systemd"
		version, _ := commandAnswer("systemctl", "--version")
		details["service_manager_version"] = firstLines(version, 1)
	}
	details["kernel"], _ = commandAnswer("uname", "-sr")
	details["node_version"], _ = commandAnswer(driver.binary, "--version")
	return details
}

func firstLines(text string, count int) string {
	lines := strings.Split(text, "\n")
	if len(lines) > count {
		lines = lines[:count]
	}
	return strings.Join(lines, "\n")
}

type acceptanceEvidence struct {
	mu          sync.Mutex
	Test        string                       `json:"test"`
	Outcome     string                       `json:"outcome"`
	GoVersion   string                       `json:"go_version"`
	Platform    string                       `json:"platform"`
	Environment map[string]string            `json:"environment"`
	Settings    map[string][]string          `json:"configured_setting_names"`
	Steps       []string                     `json:"steps"`
	States      map[string]map[string]any    `json:"states"`
	Jobs        map[string]managerJob        `json:"manager_answers"`
	Processes   map[string]processInspection `json:"process_inspections"`
	Skipped     []string                     `json:"cleanup_skipped"`
	Events      map[string][]string          `json:"observed_events"`
	replace     []string
}

func newAcceptanceEvidence(t *testing.T, driver acceptanceDriver, root string) *acceptanceEvidence {
	evidence := &acceptanceEvidence{
		Test: t.Name(), Outcome: "incomplete", GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
		Environment: driver.describe(), Settings: map[string][]string{}, States: map[string]map[string]any{},
		Jobs: map[string]managerJob{}, Events: map[string][]string{}, Processes: map[string]processInspection{}, Skipped: []string{},
		replace: []string{root, "<work>"},
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		evidence.replace = append(evidence.replace, home, "<home>")
	}
	if temp := os.Getenv("RUNNER_TEMP"); temp != "" {
		evidence.replace = append(evidence.replace, temp, "<runner-temp>")
	}
	return evidence
}

func (evidence *acceptanceEvidence) sanitize(text string) string {
	return strings.NewReplacer(evidence.replace...).Replace(text)
}

func (evidence *acceptanceEvidence) step(format string, args ...any) {
	evidence.mu.Lock()
	defer evidence.mu.Unlock()
	evidence.Steps = append(evidence.Steps, evidence.sanitize(fmt.Sprintf(format, args...)))
}

func (evidence *acceptanceEvidence) state(label string, status serviceStatusJSON) {
	raw, _ := json.Marshal(status)
	var fields map[string]any
	_ = json.Unmarshal([]byte(evidence.sanitize(string(raw))), &fields)
	evidence.mu.Lock()
	defer evidence.mu.Unlock()
	evidence.States[label] = fields
}

func (evidence *acceptanceEvidence) job(label string, job managerJob) {
	job.Answer = evidence.sanitize(job.Answer)
	evidence.mu.Lock()
	defer evidence.mu.Unlock()
	evidence.Jobs[label] = job
}

func (evidence *acceptanceEvidence) processes(label string, inspection processInspection) {
	inspection.Answer = evidence.sanitize(inspection.Answer)
	evidence.mu.Lock()
	defer evidence.mu.Unlock()
	evidence.Processes[label] = inspection
}

func (evidence *acceptanceEvidence) skipped(format string, args ...any) {
	evidence.mu.Lock()
	defer evidence.mu.Unlock()
	evidence.Skipped = append(evidence.Skipped, evidence.sanitize(fmt.Sprintf(format, args...)))
}

func (evidence *acceptanceEvidence) settings(name string, lines []string) {
	names := make([]string, 0, len(lines))
	for _, line := range lines {
		key, _, _ := strings.Cut(line, "=")
		names = append(names, key)
	}
	sort.Strings(names)
	evidence.mu.Lock()
	defer evidence.mu.Unlock()
	evidence.Settings[name] = names
}

func (evidence *acceptanceEvidence) events(name string, events []serviceTestEvent) {
	observed := make([]string, 0, len(events))
	for _, event := range events {
		entry := event.EventType
		if event.EventType == "run.status.changed" {
			entry += " " + evidence.sanitize(event.Payload)
		}
		observed = append(observed, entry)
	}
	evidence.mu.Lock()
	defer evidence.mu.Unlock()
	evidence.Events[name] = observed
}

func (evidence *acceptanceEvidence) write(t *testing.T) {
	dir := os.Getenv(serviceEvidenceVariable)
	if dir == "" {
		return
	}
	evidence.mu.Lock()
	defer evidence.mu.Unlock()
	if !t.Failed() && evidence.Outcome == "completed" {
		evidence.Outcome = "passed"
	} else {
		evidence.Outcome = "failed"
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(evidence); err != nil {
		t.Errorf("encode the acceptance record: %v", err)
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Errorf("create the acceptance record directory: %v", err)
		return
	}
	name := strings.NewReplacer("/", "-", " ", "-").Replace(t.Name()) + "-" + runtime.GOOS + ".json"
	if err := os.WriteFile(filepath.Join(dir, name), encoded.Bytes(), 0o600); err != nil {
		t.Errorf("write the acceptance record: %v", err)
	}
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
	claude string
	path   string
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
	inputs := acceptanceInputs{claude: os.Getenv("OPENLINKER_TEST_NATIVE_CLAUDE_BIN")}
	if inputs.claude == "" {
		t.Skip("set OPENLINKER_TEST_NATIVE_CLAUDE_BIN to the pinned official client")
	}
	tools := []string{"rg"}
	if runtime.GOOS == "linux" {
		tools = append(tools, "bwrap", "socat")
	}
	directories := []string{}
	for _, tool := range tools {
		resolved, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("%s is required on PATH for the client sandbox: %v", tool, err)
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

func randomSuffix(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 4)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw)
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
	evidence := newAcceptanceEvidence(t, driver, root)
	model := newModelFixture(t)
	model.plainJSON = !inputs.native()
	run := prefix + "-" + randomSuffix(t)
	var attempted []string
	instances := map[string]acceptanceInstance{}
	ownedBy := "OPENLINKER_AGENT_NODE_DATA_DIR=" + filepath.Join(root, "runtime") + string(filepath.Separator)
	t.Cleanup(func() {
		for name, target := range instances {
			evidence.events(name, target.core.snapshot().events)
		}
		for _, name := range attempted {
			stdout, _, err := driver.service("status", "--name", name, "--json")
			if err != nil {
				continue
			}
			var known struct {
				EnvPath string `json:"env_path"`
			}
			if json.Unmarshal([]byte(stdout), &known) != nil || known.EnvPath == "" {
				evidence.skipped("%s: its status could not be read, so it was left alone", name)
				continue
			}
			raw, err := os.ReadFile(known.EnvPath)
			if err != nil || !strings.Contains(string(raw), ownedBy) {
				evidence.skipped("%s: its service.env does not carry the values of this run, so it was left alone", name)
				t.Errorf("%s exists but does not carry the values of this run; it was not removed", name)
				continue
			}
			_, _, _ = driver.service("uninstall", "--name", name, "--purge-env")
		}
		evidence.write(t)
	})
	instance := func(label string, waitEvent bool) acceptanceInstance {
		name := run + "-" + label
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
		evidence.settings(label, lines)
		target := acceptanceInstance{name: name, core: core, dataDir: dataDir, envFile: envFile}
		instances[label] = target
		return target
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
	attempt := func(target acceptanceInstance) (string, string, error) {
		t.Helper()
		_, stderr, err := driver.service("status", "--name", target.name)
		if err == nil || !strings.Contains(stderr+err.Error(), "not installed") {
			t.Fatalf("a service named %s exists before this run installed it (%v %s); it is not touched", target.name, err, stderr)
		}
		attempted = append(attempted, target.name)
		return driver.service("install", "--name", target.name, "--env-file", target.envFile)
	}
	install := func(target acceptanceInstance) {
		t.Helper()
		stdout, stderr, err := attempt(target)
		if err != nil || !strings.Contains(stdout, "connected to the platform") || strings.Contains(stdout, "not connected") {
			t.Fatalf("install %s: %v\nstdout: %s\nstderr: %s\nlogs: %s", target.name, err, stdout, stderr, driver.logs(target.name))
		}
		evidence.step("installed %s and it connected", target.name)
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
		evidence.step("%s completed Run %d through its provider", target.name, count)
	}
	assertGone := func(label string, target acceptanceInstance, unitPath string) {
		t.Helper()
		job := driver.job(target.name, unitPath)
		evidence.job(label, job)
		if job.Registered || job.PID != 0 {
			t.Fatalf("%s: the service manager still knows %s: %#v", label, target.name, job)
		}
		inspection := driver.processes(target.name)
		evidence.processes(label, inspection)
		if inspection.Failure != "" {
			t.Fatalf("%s: the processes of %s could not be inspected: %s (%q)", label, target.name, inspection.Failure, inspection.Answer)
		}
		if len(inspection.PIDs) != 0 {
			t.Fatalf("%s: processes of %s still exist: %v", label, target.name, inspection.PIDs)
		}
		if _, err := os.Stat(unitPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: the unit of %s still exists: %v", label, target.name, err)
		}
	}

	first := instance("a", false)
	install(first)
	first.core.enqueue(nativeRun(1, "session-a"))
	waitResult(first, 1)
	if model.calls.Load() == 0 {
		t.Fatal("the service never reached the model fixture through the provider client")
	}
	running := status(first.name)
	evidence.state("a after install", running)
	if !running.Installed || !running.Active || !running.Connected || running.PID == 0 || running.LogLocation == "" || !strings.Contains(running.Note, "one Run at a time") {
		t.Fatalf("status = %#v", running)
	}
	registered := driver.job(first.name, running.UnitPath)
	evidence.job("a while running", registered)
	alive := driver.processes(first.name)
	evidence.processes("a while running", alive)
	if alive.Failure != "" || len(alive.PIDs) != 1 || alive.PIDs[0] != running.PID {
		t.Fatalf("the process inspection does not see the running service: %#v, status pid %d", alive, running.PID)
	}
	if !registered.Registered || registered.PID != running.PID {
		t.Fatalf("the service manager does not run the process that status reports: %#v, status pid %d", registered, running.PID)
	}
	worker := first.core.snapshot().hellos[0].WorkerID

	if err := killProcess(running.PID); err != nil {
		t.Fatal(err)
	}
	serviceEventually(t, 2*time.Minute, "automatic recovery after the process was killed", func() bool {
		current := status(first.name)
		return current.Connected && current.PID != 0 && current.PID != running.PID
	})
	evidence.state("a after kill and recovery", status(first.name))
	hellos := first.core.snapshot().hellos
	if recovered := hellos[len(hellos)-1]; recovered.WorkerID != worker {
		t.Fatalf("the recovered service lost its Worker identity: %s -> %s", worker, recovered.WorkerID)
	}
	evidence.step("%s recovered after its process was killed, with the same Worker identity", first.name)

	second := instance("b", true)
	install(second)
	if inputs.native() {
		assertSharedLoginRunsSerially(t, driver, model, first, second, loginHome, root, waitResult)
		evidence.step("two instances that share a login directory ran one Run at a time")
	} else {
		second.core.enqueue(nativeRun(3, "session-b"))
		waitResult(second, 1)
	}

	conflict := instance("c", false)
	raw, err := os.ReadFile(conflict.envFile)
	if err != nil {
		t.Fatal(err)
	}
	conflicting := strings.Replace(string(raw), "OPENLINKER_AGENT_NODE_DATA_DIR="+conflict.dataDir, "OPENLINKER_AGENT_NODE_DATA_DIR="+first.dataDir, 1)
	if err := os.WriteFile(conflict.envFile, []byte(conflicting), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := attempt(conflict); err == nil || !strings.Contains(stderr+err.Error(), first.name) {
		t.Fatalf("a second instance on the same data directory was installed: %v %s", err, stderr)
	}
	evidence.step("a second instance on the data directory of %s was refused", first.name)

	held := instance("d", false)
	holder, err := openlinker.OpenFileRuntimeStore(held.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	heldIdentity := holder.Identity()
	_, stderr, err := attempt(held)
	if err == nil || !strings.Contains(stderr+err.Error(), "in use") {
		_ = holder.Close()
		t.Fatalf("install against a held data directory: %v %s", err, stderr)
	}
	rolledBack := status(held.name)
	evidence.state("d after rollback", rolledBack)
	if rolledBack.Installed || rolledBack.Active || rolledBack.Incomplete || rolledBack.EnvPath == "" {
		_ = holder.Close()
		t.Fatalf("status after the rollback = %#v", rolledBack)
	}
	func() {
		defer holder.Close()
		assertGone("d after rollback", held, rolledBack.UnitPath)
		if info, err := os.Stat(rolledBack.EnvPath); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("service.env after the rollback: %v", err)
		}
	}()
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(driver.restartWindow())
	assertGone("d after the lock was released", held, rolledBack.UnitPath)
	if identity, spool := reopenStore(t, held.dataDir); identity.WorkerID != heldIdentity.WorkerID || !spool.Empty {
		t.Fatalf("the rolled back install changed or retook the held data directory: %#v %#v", identity, spool)
	}
	evidence.step("an install against a held data directory failed, was rolled back, and no delayed restart took the directory")

	unitPaths := map[string]string{}
	for label, target := range map[string]acceptanceInstance{"a": first, "b": second} {
		before := status(target.name)
		unitPaths[label] = before.UnitPath
		if _, _, err := driver.service("uninstall", "--name", target.name); err != nil {
			t.Fatalf("uninstall %s: %v", target.name, err)
		}
		assertGone(label+" after uninstall", target, before.UnitPath)
		if info, err := os.Stat(before.EnvPath); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("service.env of %s was not retained: %v", target.name, err)
		}
		after := status(target.name)
		evidence.state(label+" after uninstall", after)
		if after.Installed || after.Active {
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
		evidence.step("uninstalled %s: unit and job gone, service.env and data directory kept until --purge-env", target.name)
	}
	time.Sleep(driver.restartWindow())
	for label, target := range map[string]acceptanceInstance{"a": first, "b": second} {
		assertGone(label+" after the restart window", target, unitPaths[label])
		reopenStore(t, target.dataDir)
	}
	evidence.mu.Lock()
	evidence.Outcome = "completed"
	evidence.mu.Unlock()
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
	parent := os.Getenv("RUNNER_TEMP")
	if parent == "" {
		t.Fatal("RUNNER_TEMP is required so the installed unit points at a binary outside the test directory")
	}
	stableDir, err := os.MkdirTemp(parent, "openlinker-agent-node-acceptance-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stableDir) })
	stable := filepath.Join(stableDir, "openlinker-agent-node")
	raw, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stable, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	runServiceAcceptance(t, installedDriver{t: t, binary: stable}, inputs, prefix)
}

func TestServiceAcceptance(t *testing.T) {
	requireRealServiceOptIn(t)
	runInstalledServiceAcceptance(t, requireAcceptanceInputs(t), "olaccept")
}

func TestServiceAcceptanceWithHTTPBackend(t *testing.T) {
	requireRealServiceOptIn(t)
	runInstalledServiceAcceptance(t, acceptanceInputs{}, "olplain")
}

func TestProcessInspectionOnlyTreatsTheNoMatchAnswerAsAbsence(t *testing.T) {
	if found := inspectProcesses("4242\n4243\n", 0); found.Failure != "" || len(found.PIDs) != 2 || found.PIDs[0] != 4242 || found.PIDs[1] != 4243 {
		t.Fatalf("matches = %#v", found)
	}
	if none := inspectProcesses("", 1); none.Failure != "" || len(none.PIDs) != 0 {
		t.Fatalf("no match = %#v", none)
	}
	for label, inspection := range map[string]processInspection{
		"syntax error":            inspectProcesses("pgrep: invalid option", 2),
		"fatal error":             inspectProcesses("", 3),
		"could not run":           inspectProcesses("", -2),
		"killed":                  inspectProcesses("", -1),
		"a match without ids":     inspectProcesses("", 0),
		"a match with other text": inspectProcesses("4242 node", 0),
		"no match with output":    inspectProcesses("pgrep: cannot open process table", 1),
	} {
		if inspection.Failure == "" {
			t.Fatalf("%s was read as a clean answer: %#v", label, inspection)
		}
	}
}
