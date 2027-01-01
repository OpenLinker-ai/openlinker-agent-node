package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/internal/agentnode"
	"github.com/OpenLinker-ai/openlinker-agent-node/internal/servicehost"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestServiceUsageFailsClosedWithoutStartingAnything(t *testing.T) {
	binary := buildTransportFixture(t, "agent-node", ".")
	shims, marker := serviceShims(t)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "usage errors must not reach discovery", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	envFile := filepath.Join(t.TempDir(), "node.env")
	for _, args := range [][]string{
		{"service"},
		{"service", "bogus"},
		{"service", "--help"},
		{"service", "install"},
		{"service", "install", "--name", "alpha"},
		{"service", "install", "--env-file", envFile},
		{"service", "install", "--name", "alpha", "--env-file", envFile, "extra"},
		{"service", "install", "--name", "alpha", "--name", "beta", "--env-file", envFile},
		{"service", "install", "--name", "alpha", "--env-file"},
		{"service", "install", "--name", "", "--env-file", envFile},
		{"service", "install", "--name", "Bad/Name", "--env-file", envFile},
		{"service", "install", "--name", "alpha", "--env-file", envFile, "--purge-env"},
		{"service", "run"},
		{"service", "run", "--name", "alpha", "extra"},
		{"service", "run", "--name", "../escape"},
		{"service", "run", "alpha"},
		{"service", "status", "--bogus"},
		{"service", "status", "--name"},
		{"service", "status", "--json", "--json"},
		{"service", "restart"},
		{"service", "restart", "--name", "alpha", "--json"},
		{"service", "uninstall"},
		{"service", "uninstall", "--purge-env"},
		{"service", "uninstall", "--name", "alpha", "--purge"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			home := t.TempDir()
			state := filepath.Join(home, "must-not-create-state")
			if err := os.WriteFile(envFile, []byte("OPENLINKER_URL="+server.URL+"\nOPENLINKER_AGENT_NODE_DATA_DIR="+state+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := []string{
				"HOME=" + home, "USERPROFILE=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, "xdg"),
				"PATH=" + shims + string(os.PathListSeparator) + os.Getenv("PATH"),
				"OPENLINKER_URL=" + server.URL,
				"OPENLINKER_AGENT_ID=" + serviceTestAgentID,
				"OPENLINKER_AGENT_TOKEN=" + serviceTestToken,
				"OPENLINKER_AGENT_NODE_DATA_DIR=" + state,
			}
			stdout, stderr, err := runServiceBinary(t, binary, env, 10*time.Second, args...)
			if err == nil || stdout != "" || !strings.Contains(stderr, "usage:") || !strings.Contains(stderr, "service install") {
				t.Fatalf("invalid service usage: error=%v stdout=%q stderr=%q", err, stdout, stderr)
			}
			if strings.Contains(stderr, serviceTestToken) {
				t.Fatalf("usage error leaked a credential: %q", stderr)
			}
			if requests.Load() != 0 {
				t.Fatalf("a usage error made %d discovery requests", requests.Load())
			}
			entries, err := os.ReadDir(home)
			if err != nil || len(entries) != 0 {
				t.Fatalf("a usage error wrote under HOME: %v %v", entries, err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a usage error reached the service manager: %v", err)
			}
		})
	}
}

func TestServiceInstallUsesCheckConfigValidation(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	sandbox := newServiceSandbox(t, filepath.Join(t.TempDir(), "binary-must-not-run"))
	dataDir := filepath.Join(sandbox.home, "runtime")
	valid := []string{
		"OPENLINKER_URL=https://core.example",
		"OPENLINKER_AGENT_ID=" + serviceTestAgentID,
		"OPENLINKER_AGENT_TOKEN=" + serviceTestToken,
		"OPENLINKER_AGENT_NODE_ADAPTER=http",
		"OPENLINKER_AGENT_NODE_HTTP_URL=http://127.0.0.1:18080/run",
	}
	lookup := func(lines []string) agentnode.EnvLookup {
		values := map[string]string{"HOME": sandbox.home}
		for _, line := range lines {
			key, value, _ := strings.Cut(line, "=")
			values[key] = value
		}
		return func(key string) string { return values[key] }
	}
	for name, extra := range map[string][]string{
		"capacity":       {"OPENLINKER_AGENT_NODE_CAPACITY=invalid", "OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir},
		"helper":         {"OPENLINKER_AGENT_NODE_HELPER=sometimes", "OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir},
		"wait event":     {"OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT=maybe", "OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir},
		"native only":    {"OPENLINKER_AGENT_NODE_HOST_AUTH_CONCURRENCY=serial", "OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir},
		"relative data":  {"OPENLINKER_AGENT_NODE_DATA_DIR=relative/runtime"},
		"missing data":   {},
		"shell data dir": {},
	} {
		t.Run(name, func(t *testing.T) {
			lines := append(append([]string(nil), valid...), extra...)
			if name == "shell data dir" {
				t.Setenv("OPENLINKER_AGENT_NODE_DATA_DIR", dataDir)
			}
			_, _, err := sandbox.command("install", "--name", "alpha", "--env-file", sandbox.envFile(lines...))
			if err == nil {
				t.Fatal("an invalid configuration was installed")
			}
			if _, want := agentnode.NewFromLookup(lookup(lines)); want != nil {
				if !strings.Contains(err.Error(), want.Error()) {
					t.Fatalf("install error %q is not the --check-config error %q", err, want)
				}
			} else if !errors.Is(err, servicehost.ErrDataDirNotAbsolute) {
				t.Fatalf("data directory error = %v", err)
			}
			if strings.Contains(err.Error(), serviceTestToken) {
				t.Fatal("the validation error echoed a credential")
			}
			if _, statErr := os.Stat(sandbox.host.ConfigDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("a rejected install wrote configuration: %v", statErr)
			}
			if sandbox.manager.startCount("alpha") != 0 {
				t.Fatal("a rejected install started the service")
			}
		})
	}
	t.Run("shell environment does not leak into the service", func(t *testing.T) {
		t.Setenv("OPENLINKER_AGENT_NODE_CAPACITY", "invalid")
		t.Setenv("OPENLINKER_AGENT_NODE_ADAPTER", "module")
		settings, err := sandbox.host.Validate(mustEnvironment(t, append(append([]string(nil), valid...), "OPENLINKER_AGENT_NODE_DATA_DIR="+dataDir)))
		if err != nil || settings.DataDir != dataDir || settings.Executable != "" || settings.ExecutableSetting != "" {
			t.Fatalf("validation read the installing shell: %#v %v", settings, err)
		}
	})
	t.Run("the service home completes native defaults", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("native configuration requires a non-root user")
		}
		settings, err := sandbox.host.Validate(mustEnvironment(t, []string{
			"OPENLINKER_URL=https://core.example",
			"OPENLINKER_AGENT_ID=" + serviceTestAgentID,
			"OPENLINKER_AGENT_TOKEN=" + serviceTestToken,
			"OPENLINKER_AGENT_NODE_ADAPTER=claude",
			"OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir,
		}))
		if err != nil || settings.Executable != "claude" || settings.ExecutableSetting != "OPENLINKER_AGENT_NODE_CLAUDE_BIN" {
			t.Fatalf("native validation with the service home = %#v %v", settings, err)
		}
		settings, err = sandbox.host.Validate(mustEnvironment(t, []string{
			"OPENLINKER_AGENT_NODE_ADAPTER=command",
			"OPENLINKER_AGENT_NODE_COMMAND=my-agent",
			"OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir,
		}))
		if err != nil || settings.Executable != "my-agent" || settings.ExecutableSetting != "OPENLINKER_AGENT_NODE_COMMAND" {
			t.Fatalf("command adapter executable = %#v %v", settings, err)
		}
	})
}

func mustEnvironment(t *testing.T, lines []string) servicehost.Environment {
	t.Helper()
	environment, err := servicehost.ParseEnvironment([]byte(strings.Join(lines, "\n") + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	return environment
}

type serviceStatusJSON struct {
	Name           string `json:"name"`
	Installed      bool   `json:"installed"`
	Incomplete     bool   `json:"install_incomplete"`
	UnitPath       string `json:"unit_path"`
	Active         bool   `json:"active"`
	State          string `json:"state"`
	PID            int    `json:"pid"`
	Connected      bool   `json:"connected"`
	Phase          string `json:"phase"`
	LastExitReason string `json:"last_exit_reason"`
	LogLocation    string `json:"log_location"`
	EnvPath        string `json:"env_path"`
	Note           string `json:"note"`
}

func (sandbox *serviceSandbox) status(name string) serviceStatusJSON {
	sandbox.t.Helper()
	stdout, _, err := sandbox.command("status", "--name", name, "--json")
	if err != nil {
		sandbox.t.Fatalf("status: %v", err)
	}
	var status serviceStatusJSON
	if err := json.Unmarshal([]byte(stdout), &status); err != nil {
		sandbox.t.Fatalf("status JSON %q: %v", stdout, err)
	}
	return status
}

func reopenStore(t *testing.T, dataDir string) (openlinker.RuntimeIdentity, openlinker.RuntimeSpoolStatus) {
	t.Helper()
	store, err := openlinker.OpenFileRuntimeStore(dataDir)
	if err != nil {
		t.Fatalf("the data directory is not released or not intact: %v", err)
	}
	defer store.Close()
	spool, err := store.SpoolStatus()
	if err != nil {
		t.Fatal(err)
	}
	return store.Identity(), spool
}

func TestServiceLifecycleWithCompiledNode(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	if testing.Short() {
		t.Skip("builds the Agent Node binary")
	}
	binary := buildTransportFixture(t, "agent-node", ".")

	t.Run("install confirms a running Node that behaves like a plain start", func(t *testing.T) {
		sandbox := newServiceSandbox(t, binary)
		sandbox.extraEnv = []string{
			"OPENLINKER_URL=http://127.0.0.1:9",
			"OPENLINKER_AGENT_NODE_CAPACITY=invalid",
			"OPENLINKER_AGENT_NODE_ADAPTER=module",
		}
		core := newServiceTestCore(t, serviceRun(1))
		backend := newServiceBackend(t)
		dataDir := filepath.Join(sandbox.home, "runtime", "alpha")
		source := sandbox.envFile(sandbox.httpEnvironment(core, backend, dataDir)...)
		stdout, stderr, err := sandbox.command("install", "--name", "alpha", "--env-file", source)
		if err != nil {
			t.Fatalf("install: %v\nstderr: %s\nlogs: %s", err, stderr, sandbox.logs("alpha"))
		}
		if !strings.Contains(stdout, "alpha") || !strings.Contains(stdout, "connected to the platform") || strings.Contains(stdout, "not connected") {
			t.Fatalf("install output = %q", stdout)
		}
		if strings.Contains(stdout+stderr, serviceTestToken) {
			t.Fatal("install output leaked a credential")
		}
		envPath := sandbox.host.EnvPath("alpha")
		if info, err := os.Stat(envPath); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("service.env: %v", err)
		}
		if info, err := os.Stat(filepath.Dir(envPath)); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("service directory: %v", err)
		}
		serviceEventually(t, 15*time.Second, "the Run from the service", func() bool {
			return len(core.snapshot().results) == 1
		})
		first := core.snapshot()
		if backend.calls.Load() != 1 || first.results[0].Status != "success" || first.results[0].AttemptIdentity.RunID != serviceRun(1).RunID {
			t.Fatalf("service Run: backend calls=%d results=%#v", backend.calls.Load(), first.results)
		}
		hello := first.hellos[0]
		if hello.AgentID != serviceTestAgentID || hello.NodeVersion != agentnode.AgentNodeVersion || hello.Capacity != int64(openlinker.RuntimeWorkerDefaultCapacity) {
			t.Fatalf("service hello = %#v", hello)
		}

		plain := newServiceTestCore(t)
		plainDataDir := filepath.Join(sandbox.home, "runtime", "plain")
		plainCommand := exec.Command(binary)
		plainCommand.Env = append([]string{"HOME=" + sandbox.home, "PATH=" + os.Getenv("PATH")}, sandbox.httpEnvironment(plain, backend, plainDataDir)...)
		if err := plainCommand.Start(); err != nil {
			t.Fatal(err)
		}
		plainDone := make(chan error, 1)
		go func() { plainDone <- plainCommand.Wait() }()
		serviceEventually(t, 15*time.Second, "the plain start", func() bool { return len(plain.snapshot().hellos) == 1 })
		_ = plainCommand.Process.Signal(syscall.SIGTERM)
		if err := <-plainDone; err != nil {
			t.Fatalf("plain start exit: %v", err)
		}
		plainHello := plain.snapshot().hellos[0]
		if plainHello.NodeVersion != hello.NodeVersion || plainHello.Capacity != hello.Capacity ||
			strings.Join(plainHello.Features, ",") != strings.Join(hello.Features, ",") ||
			plainHello.ContractDigest != hello.ContractDigest || plainHello.NodeID != hello.NodeID {
			t.Fatalf("service hello %#v differs from the plain start %#v", hello, plainHello)
		}

		status := sandbox.status("alpha")
		pid := sandbox.manager.pid("alpha")
		if !status.Installed || !status.Active || !status.Connected || status.PID != pid || pid == 0 || status.Phase != "ready" ||
			status.LogLocation != sandbox.manager.LogFile("alpha") || status.EnvPath != envPath ||
			!strings.Contains(status.Note, "one Run at a time") {
			t.Fatalf("status = %#v (manager pid %d)", status, pid)
		}
		text, _, err := sandbox.command("status", "--name", "alpha")
		if err != nil || !strings.Contains(text, "connected") || !strings.Contains(text, sandbox.manager.LogFile("alpha")) ||
			!strings.Contains(text, "one Run at a time") || strings.Contains(text, serviceTestToken) {
			t.Fatalf("status text = %q %v", text, err)
		}
		listing, _, err := sandbox.command("status")
		if err != nil || !strings.Contains(listing, "alpha") {
			t.Fatalf("status listing = %q %v", listing, err)
		}

		if err := killProcess(pid); err != nil {
			t.Fatal(err)
		}
		serviceEventually(t, 20*time.Second, "recovery after the process was killed", func() bool {
			current := sandbox.status("alpha")
			return current.Connected && current.PID != 0 && current.PID != pid
		})
		recovered := core.snapshot()
		if len(recovered.hellos) != 2 || recovered.hellos[1].WorkerID != hello.WorkerID ||
			recovered.hellos[1].SessionEpoch <= hello.SessionEpoch || recovered.hellos[1].NodeID != hello.NodeID {
			t.Fatalf("recovered identity = %#v, first %#v", recovered.hellos, hello)
		}

		killedPID := sandbox.manager.pid("alpha")
		if _, _, err := sandbox.command("restart", "--name", "alpha"); err != nil {
			t.Fatalf("restart: %v", err)
		}
		serviceEventually(t, 20*time.Second, "the restarted service", func() bool {
			current := sandbox.status("alpha")
			return current.Connected && current.PID != 0 && current.PID != killedPID
		})
		if hellos := core.snapshot().hellos; len(hellos) != 3 || hellos[2].WorkerID != hello.WorkerID {
			t.Fatalf("restart identity = %#v", hellos)
		}

		stdout, _, err = sandbox.command("uninstall", "--name", "alpha")
		if err != nil || !strings.Contains(stdout, envPath) {
			t.Fatalf("uninstall = %q %v", stdout, err)
		}
		if _, err := os.Stat(sandbox.manager.UnitPath("alpha")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the unit survived uninstall: %v", err)
		}
		retained, err := os.ReadFile(envPath)
		want, _ := os.ReadFile(source)
		if err != nil || string(retained) != string(want) {
			t.Fatalf("service.env was not retained unchanged: %v", err)
		}
		if after := sandbox.status("alpha"); after.Installed || after.Active || after.Connected || after.LastExitReason == "" {
			t.Fatalf("status after uninstall = %#v", after)
		}
		identity, spool := reopenStore(t, dataDir)
		if identity.WorkerID != hello.WorkerID || !spool.Empty {
			t.Fatalf("data directory after uninstall: identity=%#v spool=%#v", identity, spool)
		}
		if _, _, err := sandbox.command("uninstall", "--name", "alpha", "--purge-env"); err != nil {
			t.Fatalf("purge: %v", err)
		}
		if _, err := os.Stat(envPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("service.env survived --purge-env: %v", err)
		}
		if identity, _ := reopenStore(t, dataDir); identity.WorkerID != hello.WorkerID {
			t.Fatal("--purge-env changed the data directory")
		}
	})

	t.Run("install fails and rolls back while a foreground process holds the data directory", func(t *testing.T) {
		sandbox := newServiceSandbox(t, binary)
		core := newServiceTestCore(t)
		core.holdDiscoveryRequests()
		backend := newServiceBackend(t)
		dataDir := filepath.Join(sandbox.home, "runtime", "held")
		holder, err := openlinker.OpenFileRuntimeStore(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Close()
		held := holder.Identity()
		source := sandbox.envFile(sandbox.httpEnvironment(core, backend, dataDir)...)
		started := time.Now()
		_, _, err = sandbox.command("install", "--name", "alpha", "--env-file", source)
		elapsed := time.Since(started)
		if !errors.Is(err, servicehost.ErrStartFailed) || !strings.Contains(err.Error(), "in use") || errors.Is(err, servicehost.ErrRollbackIncomplete) {
			t.Fatalf("install against a held data directory = %v\nlogs: %s", err, sandbox.logs("alpha"))
		}
		if elapsed >= 4*time.Second {
			t.Fatalf("the failure waited %s, as long as a discovery timeout", elapsed)
		}
		if core.discoveryRequests.Load() != 0 {
			t.Fatalf("the service asked the platform %d times before it held the data directory", core.discoveryRequests.Load())
		}
		if _, err := os.Stat(sandbox.manager.UnitPath("alpha")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the unit survived the rollback: %v", err)
		}
		if pid := sandbox.manager.pid("alpha"); pid != 0 {
			t.Fatalf("the service still runs after the rollback (pid %d)", pid)
		}
		if info, err := os.Stat(sandbox.host.EnvPath("alpha")); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("service.env after the rollback: %v", err)
		}
		if after := holder.Identity(); after != held {
			t.Fatalf("the holder's identity changed: %#v -> %#v", held, after)
		}
		if err := holder.Close(); err != nil {
			t.Fatal(err)
		}
		if identity, spool := reopenStore(t, dataDir); identity.WorkerID != held.WorkerID || !spool.Empty {
			t.Fatalf("the data directory changed: %#v %#v", identity, spool)
		}
		if status := sandbox.status("alpha"); status.Installed || !strings.Contains(status.LastExitReason, "in use") {
			t.Fatalf("status after the rollback = %#v", status)
		}
	})

	t.Run("install accepts a locked Node while the platform is unavailable", func(t *testing.T) {
		sandbox := newServiceSandbox(t, binary)
		sandbox.host.StartTimeout = 3 * time.Second
		core := newServiceTestCore(t)
		core.failSessions.Store(true)
		backend := newServiceBackend(t)
		dataDir := filepath.Join(sandbox.home, "runtime", "waiting")
		source := sandbox.envFile(sandbox.httpEnvironment(core, backend, dataDir)...)
		stdout, stderr, err := sandbox.command("install", "--name", "alpha", "--env-file", source)
		if err != nil {
			t.Fatalf("install while the platform is unavailable: %v\nlogs: %s", err, sandbox.logs("alpha"))
		}
		if !strings.Contains(stdout, "not connected to the platform yet") || !strings.Contains(stdout+stderr, "service status --name alpha") {
			t.Fatalf("install output = %q %q", stdout, stderr)
		}
		status := sandbox.status("alpha")
		if !status.Installed || !status.Active || status.Connected || status.Phase != "locked" || status.PID != sandbox.manager.pid("alpha") {
			t.Fatalf("status = %#v", status)
		}
		if _, err := openlinker.OpenFileRuntimeStore(dataDir); !errors.Is(err, openlinker.ErrDataDirLocked) {
			t.Fatalf("the service does not hold the data directory: %v", err)
		}
		core.failSessions.Store(false)
		serviceEventually(t, 20*time.Second, "the connection after the platform returned", func() bool {
			return sandbox.status("alpha").Connected
		})
		if sandbox.manager.startCount("alpha") != 1 {
			t.Fatalf("the service restarted %d times while it waited", sandbox.manager.startCount("alpha"))
		}
		if _, _, err := sandbox.command("uninstall", "--name", "alpha", "--purge-env"); err != nil {
			t.Fatal(err)
		}
		reopenStore(t, dataDir)
	})

	t.Run("a failed install prints the warning that explains it", func(t *testing.T) {
		sandbox := newServiceSandbox(t, binary)
		core := newServiceTestCore(t)
		dataDir := filepath.Join(sandbox.home, "runtime", "missing-provider")
		source := sandbox.envFile(
			"OPENLINKER_URL="+core.server.URL,
			"OPENLINKER_AGENT_ID="+serviceTestAgentID,
			"OPENLINKER_AGENT_TOKEN="+serviceTestToken,
			"OPENLINKER_AGENT_NODE_DATA_DIR="+dataDir,
			"OPENLINKER_AGENT_NODE_TRANSPORT=pull",
			"OPENLINKER_AGENT_NODE_ADAPTER=claude",
			"OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off",
			"OPENLINKER_AGENT_NODE_CLAUDE_WORKSPACE="+sandbox.home,
			"OPENLINKER_AGENT_NODE_CLAUDE_BIN=provider-that-is-not-installed",
			"PATH="+serviceUnitPath,
		)
		stdout, stderr, err := sandbox.command("install", "--name", "alpha", "--env-file", source)
		if !errors.Is(err, servicehost.ErrStartFailed) || stdout != "" {
			t.Fatalf("install with a missing provider = %v %q\nlogs: %s", err, stdout, sandbox.logs("alpha"))
		}
		if !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, "OPENLINKER_AGENT_NODE_CLAUDE_BIN") || !strings.Contains(stderr, "PATH") {
			t.Fatalf("the failed install did not print the PATH warning: %q", stderr)
		}
		if strings.Contains(stderr, "provider-that-is-not-installed") || strings.Contains(stderr, serviceUnitPath) {
			t.Fatalf("the warning prints configured values: %q", stderr)
		}
		if core.discoveryRequests.Load() != 0 {
			t.Fatal("a Node without its provider reached the platform")
		}
		if _, err := os.Stat(sandbox.manager.UnitPath("alpha")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the unit survived the rollback: %v", err)
		}
	})

	t.Run("a second instance cannot reuse an installed data directory", func(t *testing.T) {
		sandbox := newServiceSandbox(t, binary)
		core := newServiceTestCore(t)
		backend := newServiceBackend(t)
		dataDir := filepath.Join(sandbox.home, "runtime", "shared")
		if _, _, err := sandbox.command("install", "--name", "alpha", "--env-file", sandbox.envFile(sandbox.httpEnvironment(core, backend, dataDir)...)); err != nil {
			t.Fatalf("install: %v\nlogs: %s", err, sandbox.logs("alpha"))
		}
		alias := filepath.Join(sandbox.home, "runtime-alias")
		if err := os.Symlink(filepath.Join(sandbox.home, "runtime"), alias); err != nil {
			t.Fatal(err)
		}
		_, _, err := sandbox.command("install", "--name", "beta", "--env-file",
			sandbox.envFile(sandbox.httpEnvironment(core, backend, filepath.Join(alias, "shared"))...))
		if !errors.Is(err, servicehost.ErrDataDirConflict) {
			t.Fatalf("second instance on the same data directory = %v", err)
		}
		if sandbox.manager.startCount("beta") != 0 {
			t.Fatal("the conflicting instance was started")
		}
		_, _, err = sandbox.command("install", "--name", "alpha", "--env-file", sandbox.envFile(sandbox.httpEnvironment(core, backend, dataDir)...))
		if !errors.Is(err, servicehost.ErrAlreadyInstalled) {
			t.Fatalf("duplicate install = %v", err)
		}
		if !sandbox.status("alpha").Connected {
			t.Fatal("a rejected install disturbed the running service")
		}
	})
}

func TestServiceRunWithCompiledNode(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	if testing.Short() {
		t.Skip("builds the Agent Node binary")
	}
	binary := buildTransportFixture(t, "agent-node", ".")

	type exitedStatus struct {
		Phase  string `json:"phase"`
		Reason string `json:"reason"`
		PID    int    `json:"pid"`
	}
	readStatus := func(t *testing.T, sandbox *serviceSandbox, file string) exitedStatus {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(sandbox.host.ServiceDir("alpha"), file))
		if err != nil {
			t.Fatal(err)
		}
		var status exitedStatus
		if err := json.Unmarshal(raw, &status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	seed := func(t *testing.T, sandbox *serviceSandbox, lines ...string) {
		t.Helper()
		dir := sandbox.host.ServiceDir("alpha")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "service.env"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("startup failures are reported before any platform request", func(t *testing.T) {
		core := newServiceTestCore(t)
		backend := newServiceBackend(t)
		for name, scenario := range map[string]struct {
			lines  func(sandbox *serviceSandbox, dataDir string) []string
			hold   bool
			reason string
			code   string
		}{
			"missing service.env": {reason: "not installed"},
			"invalid configuration": {reason: "--check-config", code: "configuration_invalid", lines: func(sandbox *serviceSandbox, dataDir string) []string {
				return append(sandbox.httpEnvironment(core, backend, dataDir), "OPENLINKER_AGENT_NODE_CAPACITY=invalid")
			}},
			"relative data directory": {reason: "absolute", code: "data_dir_not_absolute", lines: func(sandbox *serviceSandbox, dataDir string) []string {
				return sandbox.httpEnvironment(core, backend, "relative/runtime")
			}},
			"held data directory": {reason: "in use", code: "data_dir_in_use", hold: true, lines: func(sandbox *serviceSandbox, dataDir string) []string {
				return sandbox.httpEnvironment(core, backend, dataDir)
			}},
		} {
			t.Run(name, func(t *testing.T) {
				sandbox := newServiceSandbox(t, binary)
				dataDir := filepath.Join(sandbox.home, "runtime")
				startID := strings.Repeat("c", 32)
				if scenario.lines != nil {
					seed(t, sandbox, scenario.lines(sandbox, dataDir)...)
					if err := os.WriteFile(filepath.Join(sandbox.host.ServiceDir("alpha"), "start-request"), []byte(startID+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if scenario.hold {
					holder, err := openlinker.OpenFileRuntimeStore(dataDir)
					if err != nil {
						t.Fatal(err)
					}
					defer holder.Close()
				}
				before := core.discoveryRequests.Load()
				stdout, stderr, err := runServiceBinary(t, binary, sandbox.childEnv(), 15*time.Second, "service", "run", "--name", "alpha")
				if err == nil || stdout != "" || !strings.Contains(stderr, scenario.reason) || strings.Contains(stderr, serviceTestToken) {
					t.Fatalf("service run: error=%v stdout=%q stderr=%q", err, stdout, stderr)
				}
				if strings.Contains(stderr, "must be a non-negative integer") {
					t.Fatalf("service run wrote the raw configuration error to its log: %q", stderr)
				}
				if core.discoveryRequests.Load() != before {
					t.Fatal("a failed start reached the platform")
				}
				if scenario.lines == nil {
					if _, err := os.Stat(sandbox.host.ConfigDir); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("a missing service created configuration: %v", err)
					}
					return
				}
				for _, file := range []string{"status.json", "start-" + startID + ".json"} {
					if status := readStatus(t, sandbox, file); status.Phase != "exited" || status.Reason != scenario.code || status.PID == 0 {
						t.Fatalf("%s = %#v", file, status)
					}
				}
				if _, err := os.Stat(filepath.Join(sandbox.host.ServiceDir("alpha"), "start-request")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the start request was not consumed: %v", err)
				}
				if !scenario.hold {
					if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("a rejected start created the data directory: %v", err)
					}
				}
			})
		}
	})

	t.Run("identity and backlog survive a start that never reaches the platform", func(t *testing.T) {
		sandbox := newServiceSandbox(t, binary)
		core := newServiceTestCore(t, serviceRun(7))
		core.rejectResults.Store(true)
		backend := newServiceBackend(t)
		dataDir := filepath.Join(sandbox.home, "runtime")
		seed(t, sandbox, sandbox.httpEnvironment(core, backend, dataDir)...)
		start := func() (*exec.Cmd, chan error) {
			command := exec.Command(binary, "service", "run", "--name", "alpha")
			command.Env = sandbox.childEnv()
			logFile, err := os.OpenFile(filepath.Join(sandbox.home, "service-run.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			command.Stdout, command.Stderr = logFile, logFile
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				done <- command.Wait()
				_ = logFile.Close()
			}()
			t.Cleanup(func() { _ = command.Process.Kill() })
			return command, done
		}
		logs := func() string {
			raw, _ := os.ReadFile(filepath.Join(sandbox.home, "service-run.log"))
			return string(raw)
		}
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("service run log:\n%s", logs())
			}
		})

		first, firstDone := start()
		serviceEventually(t, 20*time.Second, "a Result that the platform refuses", func() bool {
			return core.snapshot().resultAttempts >= 1
		})
		if err := first.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		<-firstDone
		hello := core.snapshot().hellos[0]
		identity, spool := reopenStore(t, dataDir)
		if identity.WorkerID != hello.WorkerID || spool.Results != 1 {
			t.Fatalf("backlog before the unreachable start: identity=%#v spool=%#v\n%s", identity, spool, logs())
		}

		core.failDiscovery.Store(true)
		discoveries := core.discoveryRequests.Load()
		_, unreachableDone := start()
		select {
		case err := <-unreachableDone:
			if err == nil {
				t.Fatalf("a start without a platform exited successfully\n%s", logs())
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("a start without a platform did not exit\n%s", logs())
		}
		if core.discoveryRequests.Load() == discoveries {
			t.Fatal("the unreachable start never asked the platform")
		}
		if status := readStatus(t, sandbox, "status.json"); status.Phase != "exited" || status.Reason != "node_stopped_with_error" {
			t.Fatalf("status after the unreachable start = %#v", status)
		}
		after, spool := reopenStore(t, dataDir)
		if after.WorkerID != hello.WorkerID || spool.Results != 1 || after.SessionEpoch <= identity.SessionEpoch+1 {
			t.Fatalf("after the unreachable start: identity=%#v (was %#v) spool=%#v", after, identity, spool)
		}

		core.failDiscovery.Store(false)
		core.rejectResults.Store(false)
		recovered, recoveredDone := start()
		serviceEventually(t, 20*time.Second, "delivery of the backlog", func() bool {
			return len(core.snapshot().results) == 1
		})
		delivered := core.snapshot()
		if delivered.results[0].AttemptIdentity.RunID != serviceRun(7).RunID || backend.calls.Load() != 1 ||
			delivered.hellos[len(delivered.hellos)-1].WorkerID != hello.WorkerID {
			t.Fatalf("backlog delivery: results=%#v backend calls=%d", delivered.results, backend.calls.Load())
		}
		serviceEventually(t, 10*time.Second, "the ready report", func() bool {
			return readStatus(t, sandbox, "status.json").Phase == "ready"
		})
		_ = recovered.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-recoveredDone:
			if err != nil {
				t.Fatalf("service run exit after SIGTERM = %v\n%s", err, logs())
			}
		case <-time.After(25 * time.Second):
			t.Fatalf("service run did not stop\n%s", logs())
		}
		if status := readStatus(t, sandbox, "status.json"); status.Phase != "exited" || status.Reason != "stopped" {
			t.Fatalf("status after a clean stop = %#v", status)
		}
		if final, spool := reopenStore(t, dataDir); final.WorkerID != hello.WorkerID || !spool.Empty {
			t.Fatalf("after delivery: identity=%#v spool=%#v", final, spool)
		}
	})
}
