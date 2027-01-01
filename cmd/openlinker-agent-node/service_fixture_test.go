package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/internal/servicehost"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const (
	serviceTestAgentID     = "22222222-2222-4222-8222-222222222222"
	serviceTestCoreID      = "33333333-3333-4333-8333-333333333333"
	serviceTestRuntimePath = "/api/v1/agent-runtime"
	serviceTestToken       = "synthetic-service-agent-token"
	serviceUnitPath        = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
)

type serviceTestRun struct {
	RunID, AttemptID, LeaseID string
	Input                     map[string]any
	Metadata                  map[string]any
}

func serviceRun(index int) serviceTestRun {
	return serviceTestRun{
		RunID:     fmt.Sprintf("44444444-4444-4444-8444-4444444444%02d", index),
		AttemptID: fmt.Sprintf("55555555-5555-4555-8555-5555555555%02d", index),
		LeaseID:   fmt.Sprintf("66666666-6666-4666-8666-6666666666%02d", index),
		Input:     map[string]any{"text": "service test"},
		Metadata:  map[string]any{"source": "service-test"},
	}
}

type serviceTestEvent struct {
	RunID     string
	EventType string
	Payload   string
}

type serviceTestCore struct {
	server *httptest.Server

	discoveryRequests atomic.Int64
	holdDiscovery     chan struct{}
	failDiscovery     atomic.Bool
	failSessions      atomic.Bool
	rejectResults     atomic.Bool

	mu             sync.Mutex
	hellos         []openlinker.RuntimeHelloPayload
	queue          []serviceTestRun
	claimed        []string
	results        []openlinker.RuntimeRunResultPayload
	resultAttempts int
	events         []serviceTestEvent
	attachments    int
}

func newServiceTestCore(t *testing.T, runs ...serviceTestRun) *serviceTestCore {
	t.Helper()
	core := &serviceTestCore{queue: append([]serviceTestRun(nil), runs...)}
	core.server = httptest.NewServer(core)
	t.Cleanup(func() {
		core.releaseDiscovery()
		core.server.Close()
	})
	return core
}

func (core *serviceTestCore) holdDiscoveryRequests() {
	core.mu.Lock()
	defer core.mu.Unlock()
	core.holdDiscovery = make(chan struct{})
}

func (core *serviceTestCore) releaseDiscovery() {
	core.mu.Lock()
	defer core.mu.Unlock()
	if core.holdDiscovery != nil {
		close(core.holdDiscovery)
		core.holdDiscovery = nil
	}
}

func (core *serviceTestCore) enqueue(run serviceTestRun) {
	core.mu.Lock()
	defer core.mu.Unlock()
	core.queue = append(core.queue, run)
}

func (core *serviceTestCore) ready() openlinker.RuntimeReadyPayload {
	core.mu.Lock()
	core.attachments++
	attachment := core.attachments
	core.mu.Unlock()
	return openlinker.RuntimeReadyPayload{
		CoreInstanceID: serviceTestCoreID, AttachmentID: fmt.Sprintf("99999999-9999-4999-8999-9999999999%02d", attachment),
		Features: openlinker.RuntimeRequiredFeatures(), OfferTTLSeconds: 30, LeaseTTLSeconds: 60,
		DatabaseTime: time.Now().UTC(),
	}
}

func serviceWriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func serviceDecode(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

func serviceIdle(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(50 * time.Millisecond):
	}
}

func (core *serviceTestCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	runtimePath := strings.TrimPrefix(path, serviceTestRuntimePath)
	post := r.Method == http.MethodPost
	switch {
	case r.Method == http.MethodGet && path == "/.well-known/openlinker.json":
		core.discoveryRequests.Add(1)
		core.mu.Lock()
		hold := core.holdDiscovery
		core.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		if core.failDiscovery.Load() {
			http.Error(w, "platform is unavailable", http.StatusServiceUnavailable)
			return
		}
		serviceWriteJSON(w, http.StatusOK, map[string]any{
			"base_urls": map[string]any{"runtime": "http://" + r.Host},
			"runtime": map[string]any{
				"enabled": true, "mtls_required": false,
				"transports": []string{"pull"}, "default_transport": "pull",
			},
		})
	case post && path == serviceTestRuntimePath+"/sessions":
		var hello openlinker.RuntimeHelloPayload
		if !serviceDecode(w, r, &hello) {
			return
		}
		if core.failSessions.Load() {
			http.Error(w, "Core is unavailable", http.StatusServiceUnavailable)
			return
		}
		core.mu.Lock()
		core.hellos = append(core.hellos, hello)
		core.mu.Unlock()
		serviceWriteJSON(w, http.StatusOK, core.ready())
	case post && strings.HasPrefix(runtimePath, "/sessions/") && strings.HasSuffix(path, "/heartbeat"):
		serviceWriteJSON(w, http.StatusOK, core.ready())
	case post && strings.HasPrefix(runtimePath, "/sessions/") && strings.HasSuffix(path, "/drain"):
		var request openlinker.RuntimeDrainPayload
		if !serviceDecode(w, r, &request) {
			return
		}
		serviceWriteJSON(w, http.StatusOK, openlinker.RuntimeDrainPayload{DeadlineAt: request.DeadlineAt, ReasonCode: request.ReasonCode})
	case post && strings.HasPrefix(runtimePath, "/sessions/") && strings.HasSuffix(path, "/close"):
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	case post && runtimePath == "/runs/claim":
		core.serveClaim(w, r)
	case post && runtimePath == "/runs/resume":
		var request openlinker.RuntimeResumePayload
		if !serviceDecode(w, r, &request) {
			return
		}
		acknowledged := map[string]bool{}
		core.mu.Lock()
		for _, result := range core.results {
			acknowledged[result.AttemptIdentity.AttemptID] = true
		}
		core.mu.Unlock()
		decisions := make([]openlinker.RuntimeResumeAcceptedPayload, len(request.Attempts))
		for index, attempt := range request.Attempts {
			decision := openlinker.RuntimeResumeAcceptedPayload{
				AttemptIdentity: attempt.AttemptIdentity, Decision: openlinker.RuntimeResumeUploadSpool,
				AllowedActions: []openlinker.RuntimeResumeAction{openlinker.RuntimeActionUploadEvents, openlinker.RuntimeActionUploadResult},
			}
			if acknowledged[attempt.AttemptIdentity.AttemptID] {
				decision.Decision = openlinker.RuntimeResumeResultAcked
				decision.AllowedActions = []openlinker.RuntimeResumeAction{openlinker.RuntimeActionClearSpool}
			} else if attempt.AttemptIdentity.RuntimeSessionID == request.RuntimeSessionID {
				expires := time.Now().Add(time.Minute).UTC()
				decision.Decision, decision.LeaseExpiresAt = openlinker.RuntimeResumeContinue, &expires
				decision.AllowedActions = append([]openlinker.RuntimeResumeAction{openlinker.RuntimeActionContinueExecution}, decision.AllowedActions...)
			}
			decisions[index] = decision
		}
		serviceWriteJSON(w, http.StatusOK, openlinker.RuntimeResumeResponse{Decisions: decisions})
	case post && strings.HasPrefix(runtimePath, "/runs/") && strings.HasSuffix(path, "/assignment-ack"):
		var request openlinker.RuntimeAssignmentAckPayload
		if !serviceDecode(w, r, &request) {
			return
		}
		serviceWriteJSON(w, http.StatusOK, openlinker.RuntimeAssignmentConfirmedPayload{
			AttemptIdentity: request.AttemptIdentity, AttemptNo: 1, LeaseExpiresAt: time.Now().Add(time.Minute).UTC(),
		})
	case post && strings.HasPrefix(runtimePath, "/runs/") && strings.HasSuffix(path, "/assignment-reject"):
		var request openlinker.RuntimeAssignmentRejectPayload
		if !serviceDecode(w, r, &request) {
			return
		}
		serviceWriteJSON(w, http.StatusOK, openlinker.RuntimeAssignmentRejectedPayload{
			AttemptIdentity: request.AttemptIdentity, Outcome: openlinker.RuntimeOfferRejected, DispatchState: openlinker.RuntimeDispatchPending,
		})
	case post && strings.HasPrefix(runtimePath, "/runs/") && strings.HasSuffix(path, "/lease-renew"):
		var request openlinker.RuntimeLeaseRenewPayload
		if !serviceDecode(w, r, &request) {
			return
		}
		serviceWriteJSON(w, http.StatusOK, openlinker.RuntimeLeaseRenewedPayload{
			AttemptIdentity: request.AttemptIdentity, LeaseExpiresAt: time.Now().Add(time.Minute).UTC(),
		})
	case post && strings.HasPrefix(runtimePath, "/runs/") && strings.HasSuffix(path, "/events"):
		var request openlinker.RuntimeRunEventPayload
		if !serviceDecode(w, r, &request) {
			return
		}
		payload, _ := json.Marshal(request.Payload)
		core.mu.Lock()
		core.events = append(core.events, serviceTestEvent{RunID: request.AttemptIdentity.RunID, EventType: request.EventType, Payload: string(payload)})
		core.mu.Unlock()
		serviceWriteJSON(w, http.StatusOK, openlinker.RuntimeRunEventAckPayload{
			ClientEventID: request.ClientEventID, ClientEventSeq: request.ClientEventSeq, Sequence: request.ClientEventSeq,
		})
	case post && strings.HasPrefix(runtimePath, "/runs/") && strings.HasSuffix(path, "/result"):
		var request openlinker.RuntimeRunResultPayload
		if !serviceDecode(w, r, &request) {
			return
		}
		core.mu.Lock()
		core.resultAttempts++
		reject := core.rejectResults.Load()
		if !reject {
			core.results = append(core.results, request)
		}
		core.mu.Unlock()
		if reject {
			http.Error(w, "result storage is unavailable", http.StatusServiceUnavailable)
			return
		}
		ack := openlinker.RuntimeRunResultAckPayload{
			ResultID: request.ResultID, Classification: openlinker.RuntimeResultSuccess,
			RunStatus: openlinker.RuntimeRunSuccess, DispatchState: openlinker.RuntimeDispatchTerminal,
		}
		if request.Status != "success" {
			ack.Classification, ack.RunStatus = openlinker.RuntimeResultNonRetryableFailure, openlinker.RuntimeRunFailed
		}
		serviceWriteJSON(w, http.StatusOK, ack)
	case r.Method == http.MethodGet && runtimePath == "/commands":
		serviceIdle(r)
		serviceWriteJSON(w, http.StatusOK, openlinker.RuntimeCommandsResponse{
			Commands: []openlinker.RuntimePendingCommand{}, DatabaseTime: time.Now().UTC(),
		})
	default:
		http.Error(w, "unexpected fake Core request", http.StatusNotFound)
	}
}

func (core *serviceTestCore) serveClaim(w http.ResponseWriter, r *http.Request) {
	var request openlinker.RuntimeClaimRequest
	if !serviceDecode(w, r, &request) {
		return
	}
	core.mu.Lock()
	var hello openlinker.RuntimeHelloPayload
	for _, candidate := range core.hellos {
		if candidate.RuntimeSessionID == request.RuntimeSessionID {
			hello = candidate
		}
	}
	if len(core.queue) == 0 || hello.RuntimeSessionID == "" {
		core.mu.Unlock()
		serviceIdle(r)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	run := core.queue[0]
	core.queue = core.queue[1:]
	core.claimed = append(core.claimed, run.RunID)
	core.mu.Unlock()
	now := time.Now().UTC()
	serviceWriteJSON(w, http.StatusOK, openlinker.RuntimeRunAssignedPayload{
		AttemptIdentity: openlinker.RuntimeAttemptIdentity{
			RunID: run.RunID, AttemptID: run.AttemptID, LeaseID: run.LeaseID, FencingToken: 1,
			NodeID: hello.NodeID, AgentID: hello.AgentID, WorkerID: hello.WorkerID, RuntimeSessionID: hello.RuntimeSessionID,
		},
		OfferNo: 1, OfferExpiresAt: now.Add(time.Minute), AttemptDeadlineAt: now.Add(4 * time.Minute),
		RunDeadlineAt: now.Add(5 * time.Minute),
		Input:         run.Input, Metadata: run.Metadata,
		NodeEnvelope: "ol_ctx_v2.header.payload.signature", AgentInvocationToken: "ol_inv_v2.header.payload.signature",
	})
}

type serviceTestSnapshot struct {
	hellos         []openlinker.RuntimeHelloPayload
	claimed        []string
	results        []openlinker.RuntimeRunResultPayload
	resultAttempts int
	events         []serviceTestEvent
}

func (core *serviceTestCore) snapshot() serviceTestSnapshot {
	core.mu.Lock()
	defer core.mu.Unlock()
	return serviceTestSnapshot{
		hellos:         append([]openlinker.RuntimeHelloPayload(nil), core.hellos...),
		claimed:        append([]string(nil), core.claimed...),
		results:        append([]openlinker.RuntimeRunResultPayload(nil), core.results...),
		resultAttempts: core.resultAttempts,
		events:         append([]serviceTestEvent(nil), core.events...),
	}
}

func serviceEventually(t *testing.T, timeout time.Duration, label string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}

type serviceBackend struct {
	server *httptest.Server
	calls  atomic.Int64
}

func newServiceBackend(t *testing.T) *serviceBackend {
	t.Helper()
	backend := &serviceBackend{}
	backend.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		backend.calls.Add(1)
		serviceWriteJSON(w, http.StatusOK, map[string]any{"output": map[string]any{"ok": true}})
	}))
	t.Cleanup(backend.server.Close)
	return backend
}

func serviceShims(t *testing.T) (dir, marker string) {
	t.Helper()
	dir = t.TempDir()
	marker = filepath.Join(dir, "service-manager-was-invoked")
	for _, name := range []string{"launchctl", "systemctl", "loginctl"} {
		script := "#!/bin/sh\necho \"" + name + " $*\" >> " + shellQuote(marker) + "\nexit 99\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir, marker
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func serviceConfigDir(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support")
	}
	return filepath.Join(home, ".config")
}

type serviceSandbox struct {
	t        *testing.T
	binary   string
	home     string
	shims    string
	marker   string
	manager  *processManager
	host     *servicehost.Host
	extraEnv []string
}

func newServiceSandbox(t *testing.T, binary string) *serviceSandbox {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sandbox := &serviceSandbox{t: t, binary: binary, home: home}
	sandbox.shims, sandbox.marker = serviceShims(t)
	sandbox.manager = &processManager{sandbox: sandbox, root: filepath.Join(home, "fake-service-manager"), units: map[string]*managedProcess{}}
	sandbox.host = &servicehost.Host{
		ConfigDir:    serviceConfigDir(home),
		HomeDir:      home,
		Executable:   binary,
		Manager:      sandbox.manager,
		Now:          time.Now,
		Sleep:        time.Sleep,
		ProcessAlive: servicehost.ProcessAlive,
		NewStartID:   servicehost.NewStartID,
		StartTimeout: 20 * time.Second,
		PollInterval: 20 * time.Millisecond,
	}
	configureServiceHost(sandbox.host)
	sandbox.host.StopTimeout = 20 * time.Second
	t.Cleanup(func() {
		sandbox.manager.shutdown()
		if raw, err := os.ReadFile(sandbox.marker); err == nil {
			t.Errorf("the real service manager command line was reached: %s", raw)
		}
	})
	return sandbox
}

func (sandbox *serviceSandbox) childEnv() []string {
	env := append([]string(nil), sandbox.extraEnv...)
	env = append(env,
		"HOME="+sandbox.home,
		"PATH="+sandbox.shims+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	if runtime.GOOS == "linux" {
		env = append(env, "XDG_CONFIG_HOME="+sandbox.host.ConfigDir)
	}
	return env
}

func (sandbox *serviceSandbox) unitEnv(spec servicehost.UnitSpec) []string {
	env := append([]string(nil), sandbox.extraEnv...)
	env = append(env, "HOME="+spec.HomeDir, "PATH="+sandbox.shims+string(os.PathListSeparator)+spec.Path)
	if runtime.GOOS == "linux" {
		env = append(env, "XDG_CONFIG_HOME="+spec.ConfigDir)
	}
	return env
}

func (sandbox *serviceSandbox) command(args ...string) (stdout, stderr string, err error) {
	sandbox.t.Helper()
	var out, errOut bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err = serviceCommand(ctx, args, &out, &errOut, sandbox.host)
	return out.String(), errOut.String(), err
}

func (sandbox *serviceSandbox) envFile(lines ...string) string {
	sandbox.t.Helper()
	path := filepath.Join(sandbox.t.TempDir(), "node.env")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		sandbox.t.Fatal(err)
	}
	return path
}

func (sandbox *serviceSandbox) httpEnvironment(core *serviceTestCore, backend *serviceBackend, dataDir string) []string {
	return []string{
		"OPENLINKER_URL=" + core.server.URL,
		"OPENLINKER_AGENT_ID=" + serviceTestAgentID,
		"OPENLINKER_AGENT_TOKEN=" + serviceTestToken,
		"OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir,
		"OPENLINKER_AGENT_NODE_TRANSPORT=pull",
		"OPENLINKER_AGENT_NODE_ADAPTER=http",
		"OPENLINKER_AGENT_NODE_HTTP_URL=" + backend.server.URL,
		"OPENLINKER_AGENT_NODE_HELPER=false",
		"OPENLINKER_AGENT_NODE_CLAIM_WAIT_SECONDS=1",
		"OPENLINKER_AGENT_NODE_COMMAND_WAIT_SECONDS=1",
		"OPENLINKER_AGENT_NODE_RETRY_MIN_MS=10",
		"OPENLINKER_AGENT_NODE_RETRY_MAX_MS=50",
	}
}

func (sandbox *serviceSandbox) logs(name string) string {
	raw, _ := os.ReadFile(sandbox.manager.LogFile(name))
	return string(raw)
}

type managedProcess struct {
	command *exec.Cmd
	done    chan struct{}
	stopped bool
	exit    string
}

type processManager struct {
	sandbox *serviceSandbox
	root    string

	mu     sync.Mutex
	units  map[string]*managedProcess
	starts map[string]int
	wg     sync.WaitGroup
}

func (manager *processManager) UnitPath(name string) string {
	return filepath.Join(manager.root, "units", name+".unit")
}

func (manager *processManager) Unit(spec servicehost.UnitSpec) ([]byte, error) {
	return json.Marshal(spec)
}

func (manager *processManager) LogFile(name string) string {
	return filepath.Join(manager.root, "logs", name+".log")
}

func (manager *processManager) LogLocation(name string) string { return manager.LogFile(name) }

func (manager *processManager) DefaultPath() string { return serviceUnitPath }

func (manager *processManager) Advisories(context.Context) []string { return nil }

func (manager *processManager) Removed(context.Context, string) error { return nil }

func (manager *processManager) spawn(name string) (*managedProcess, error) {
	raw, err := os.ReadFile(manager.UnitPath(name))
	if err != nil {
		return nil, err
	}
	var spec servicehost.UnitSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(manager.LogFile(name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	command := exec.Command(spec.Executable, spec.Arguments...)
	command.Dir = spec.WorkingDirectory
	command.Env = manager.sandbox.unitEnv(spec)
	command.Stdout, command.Stderr = logFile, logFile
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		return nil, err
	}
	process := &managedProcess{command: command, done: make(chan struct{})}
	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		waitErr := command.Wait()
		_ = logFile.Close()
		manager.mu.Lock()
		if waitErr != nil {
			process.exit = waitErr.Error()
		} else {
			process.exit = "exit status 0"
		}
		restart := !process.stopped && waitErr != nil && manager.units[name] == process
		manager.mu.Unlock()
		close(process.done)
		if restart {
			time.Sleep(100 * time.Millisecond)
			manager.mu.Lock()
			defer manager.mu.Unlock()
			if manager.units[name] == process && !process.stopped {
				if next, err := manager.spawn(name); err == nil {
					manager.units[name] = next
				}
			}
		}
	}()
	if manager.starts == nil {
		manager.starts = map[string]int{}
	}
	manager.starts[name]++
	return process, nil
}

func (manager *processManager) Start(_ context.Context, name string) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if current := manager.units[name]; current != nil && !current.stopped {
		return fmt.Errorf("unit %s is already loaded", name)
	}
	process, err := manager.spawn(name)
	if err != nil {
		return err
	}
	manager.units[name] = process
	return nil
}

func (manager *processManager) halt(name string) {
	manager.mu.Lock()
	process := manager.units[name]
	if process != nil {
		process.stopped = true
	}
	manager.mu.Unlock()
	if process == nil {
		return
	}
	_ = process.command.Process.Signal(syscall.SIGTERM)
	select {
	case <-process.done:
	case <-time.After(25 * time.Second):
		_ = process.command.Process.Kill()
		<-process.done
	}
}

func (manager *processManager) Stop(_ context.Context, name string) error {
	manager.halt(name)
	manager.mu.Lock()
	delete(manager.units, name)
	manager.mu.Unlock()
	return nil
}

func (manager *processManager) Restart(ctx context.Context, name string) error {
	manager.mu.Lock()
	_, loaded := manager.units[name]
	manager.mu.Unlock()
	if !loaded {
		return fmt.Errorf("unit %s is not loaded", name)
	}
	if err := manager.Stop(ctx, name); err != nil {
		return err
	}
	return manager.Start(ctx, name)
}

func (manager *processManager) State(_ context.Context, name string) (servicehost.UnitState, error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	process := manager.units[name]
	if process == nil {
		return servicehost.UnitState{Job: servicehost.JobStopped, Detail: "not loaded"}, nil
	}
	select {
	case <-process.done:
		job := servicehost.JobUnsettled
		if process.stopped {
			job = servicehost.JobStopped
		}
		return servicehost.UnitState{Job: job, Detail: "waiting", LastExit: process.exit}, nil
	default:
		return servicehost.UnitState{Job: servicehost.JobRunning, PID: process.command.Process.Pid, Detail: "running"}, nil
	}
}

func (manager *processManager) pid(name string) int {
	state, _ := manager.State(context.Background(), name)
	return state.PID
}

func (manager *processManager) lastExit(name string) string {
	state, _ := manager.State(context.Background(), name)
	return state.LastExit
}

func (manager *processManager) startCount(name string) int {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	return manager.starts[name]
}

func (manager *processManager) shutdown() {
	manager.mu.Lock()
	names := make([]string, 0, len(manager.units))
	for name := range manager.units {
		names = append(names, name)
	}
	manager.mu.Unlock()
	for _, name := range names {
		manager.halt(name)
	}
	manager.wg.Wait()
}

func killProcess(pid int) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return process.Kill()
}

func runServiceBinary(t *testing.T, binary string, env []string, timeout time.Duration, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Dir = t.TempDir()
	command.Env = env
	var out, errOut bytes.Buffer
	command.Stdout, command.Stderr = &out, &errOut
	err = command.Run()
	if ctx.Err() != nil {
		t.Fatalf("%v exceeded %s\n%s", args, timeout, errOut.String())
	}
	return out.String(), errOut.String(), err
}
