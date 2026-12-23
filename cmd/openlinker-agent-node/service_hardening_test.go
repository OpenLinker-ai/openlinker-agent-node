package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/internal/agentnode"
	"github.com/OpenLinker-ai/openlinker-agent-node/internal/servicehost"
)

const serviceCanary = "sk-synthetic-secret-looking-canary"

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestServiceValidationSeesTheServiceWorkingDirectoryAndEnvironment(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	sandbox := newServiceSandbox(t, filepath.Join(t.TempDir(), "binary-must-not-run"))
	elsewhere := t.TempDir()
	t.Chdir(elsewhere)
	t.Setenv("HOME", filepath.Join(elsewhere, "shell-home"))
	t.Setenv("OPENLINKER_AGENT_NODE_CWD", filepath.Join(elsewhere, "shell-cwd"))
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(sandbox.home, "runtime")
	node, err := validateServiceConfiguration(sandbox.host, mustEnvironment(t, []string{
		"OPENLINKER_AGENT_NODE_ADAPTER=command",
		"OPENLINKER_AGENT_NODE_COMMAND=my-agent",
		"OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir,
	}))
	if err != nil {
		t.Fatal(err)
	}
	command, ok := node.Adapter.(agentnode.CommandAdapter)
	if !ok || command.CWD != sandbox.home {
		t.Fatalf("validation did not run in the service working directory: %#v", node.Adapter)
	}
	node, err = validateServiceConfiguration(sandbox.host, mustEnvironment(t, []string{
		"OPENLINKER_AGENT_NODE_ADAPTER=claude",
		"OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off",
		"OPENLINKER_AGENT_NODE_DATA_DIR=" + dataDir,
	}))
	if err != nil {
		t.Fatal(err)
	}
	native, ok := node.Adapter.(*agentnode.NativeAdapter)
	if !ok || native.Config.Workspace != sandbox.home {
		t.Fatalf("the default Claude workspace is not the service working directory: %#v", node.Adapter)
	}
	if after, err := os.Getwd(); err != nil || after != before {
		t.Fatalf("validation left the installer in %s (%v), started in %s", after, err, before)
	}
	seen := map[string]string{}
	lookup := serviceLookup(sandbox.host, mustEnvironment(t, []string{"FROM_FILE=1", "PATH=/opt/from-file"}))
	for _, name := range []string{"HOME", "PATH", "XDG_CONFIG_HOME", "FROM_FILE", "OPENLINKER_AGENT_NODE_CWD", "USER"} {
		seen[name] = lookup(name)
	}
	if seen["HOME"] != sandbox.home || seen["PATH"] != "/opt/from-file" || seen["FROM_FILE"] != "1" ||
		seen["OPENLINKER_AGENT_NODE_CWD"] != "" || seen["USER"] != "" {
		t.Fatalf("validation lookup = %v", seen)
	}
	if runtime.GOOS == "linux" && seen["XDG_CONFIG_HOME"] != sandbox.host.ConfigDir || runtime.GOOS != "linux" && seen["XDG_CONFIG_HOME"] != "" {
		t.Fatalf("validation sees configuration root %q", seen["XDG_CONFIG_HOME"])
	}
}

func TestServiceHardeningWithCompiledNode(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the service command is supported on macOS and Linux")
	}
	if testing.Short() {
		t.Skip("builds the Agent Node binary")
	}
	binary := buildTransportFixture(t, "agent-node", ".")

	t.Run("the service environment is the base set plus service.env", func(t *testing.T) {
		sandbox := newServiceSandbox(t, binary)
		sandbox.extraEnv = []string{
			"ANTHROPIC_API_KEY=inherited-canary", "ANTHROPIC_AUTH_TOKEN=inherited-canary", "CLAUDE_CONFIG_DIR=/inherited/claude",
			"CODEX_HOME=/inherited/codex", "CODEX_API_KEY=inherited-canary", "OPENAI_API_KEY=inherited-canary",
			"HTTPS_PROXY=http://inherited.invalid:1", "SSL_CERT_FILE=/inherited/ca.pem", "XDG_DATA_HOME=/inherited/data",
			"SSH_AUTH_SOCK=/inherited/agent", "OPENLINKER_AGENT_NODE_CAPACITY=invalid", "OPENLINKER_AGENT_TOKEN=inherited-canary",
			"XDG_CONFIG_HOME=/inherited/config", "HOME=/inherited/home", "LC_MESSAGES=C",
		}
		core := newServiceTestCore(t, serviceRun(11))
		dump := filepath.Join(sandbox.home, "command-environment")
		script := filepath.Join(sandbox.home, "print-environment")
		writeExecutable(t, script, "#!/bin/sh\ncat >/dev/null\nenv > "+shellQuote(dump)+"\npwd > "+shellQuote(dump+".cwd")+"\nprintf '{\"output\":{\"ok\":true}}'\n")
		dataDir := filepath.Join(sandbox.home, "runtime", "environment")
		source := sandbox.envFile(
			"OPENLINKER_URL="+core.server.URL,
			"OPENLINKER_AGENT_ID="+serviceTestAgentID,
			"OPENLINKER_AGENT_TOKEN="+serviceTestToken,
			"OPENLINKER_AGENT_NODE_DATA_DIR="+dataDir,
			"OPENLINKER_AGENT_NODE_TRANSPORT=pull",
			"OPENLINKER_AGENT_NODE_ADAPTER=command",
			"OPENLINKER_AGENT_NODE_COMMAND="+script,
			"OPENLINKER_AGENT_NODE_HELPER=false",
			"OPENLINKER_AGENT_NODE_CLAIM_WAIT_SECONDS=1",
			"OPENLINKER_AGENT_NODE_COMMAND_WAIT_SECONDS=1",
			"OPENLINKER_AGENT_NODE_ENV_ALLOWLIST=ANTHROPIC_API_KEY,ANTHROPIC_AUTH_TOKEN,CLAUDE_CONFIG_DIR,CODEX_HOME,CODEX_API_KEY,OPENAI_API_KEY,HTTPS_PROXY,SSL_CERT_FILE,XDG_DATA_HOME,XDG_CONFIG_HOME,SSH_AUTH_SOCK,OPENLINKER_AGENT_TOKEN,SERVICE_ENV_MARKER,USER",
			"SERVICE_ENV_MARKER=from-service-env",
			"ANTHROPIC_API_KEY=from-service-env",
		)
		if _, stderr, err := sandbox.command("install", "--name", "alpha", "--env-file", source); err != nil {
			t.Fatalf("install: %v\nstderr: %s\nlogs: %s", err, stderr, sandbox.logs("alpha"))
		}
		serviceEventually(t, 20*time.Second, "the Run through the command adapter", func() bool {
			return len(core.snapshot().results) == 1
		})
		raw, err := os.ReadFile(dump)
		if err != nil {
			t.Fatalf("the command never ran: %v\nlogs: %s", err, sandbox.logs("alpha"))
		}
		environment := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			name, value, _ := strings.Cut(line, "=")
			environment[name] = value
			if strings.Contains(line, "inherited") {
				t.Fatalf("an inherited value reached the provider process: %s", line)
			}
		}
		if environment["SERVICE_ENV_MARKER"] != "from-service-env" || environment["ANTHROPIC_API_KEY"] != "from-service-env" ||
			environment["OPENLINKER_AGENT_TOKEN"] != serviceTestToken || environment["HOME"] != sandbox.home {
			t.Fatalf("provider environment = %v", environment)
		}
		if _, leaked := environment["CODEX_HOME"]; leaked {
			t.Fatalf("provider environment = %v", environment)
		}
		if runtime.GOOS == "linux" && environment["XDG_CONFIG_HOME"] != sandbox.host.ConfigDir {
			t.Fatalf("the configuration root was redirected to %q", environment["XDG_CONFIG_HOME"])
		}
		cwd, err := os.ReadFile(dump + ".cwd")
		if err != nil || strings.TrimSpace(string(cwd)) != sandbox.home {
			t.Fatalf("provider working directory = %q %v, validated with %s", cwd, err, sandbox.home)
		}
	})

	for label, survivingRequest := range map[string]bool{
		"a restart after the installer died does not serve and is recoverable":          false,
		"a first start after the installer died before the claim does not serve either": true,
	} {
		t.Run(label, func(t *testing.T) {
			interruptedInstall(t, binary, survivingRequest)
		})
	}

	t.Run("diagnostics never persist or print configuration values", func(t *testing.T) {
		diagnosticsKeepValuesOut(t, binary)
	})
}

func interruptedInstall(t *testing.T, binary string, survivingRequest bool) {
	{
		sandbox := newServiceSandbox(t, binary)
		core := newServiceTestCore(t)
		backend := newServiceBackend(t)
		dataDir := filepath.Join(sandbox.home, "runtime", "interrupted")
		dir := sandbox.host.ServiceDir("alpha")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		lines := strings.Join(sandbox.httpEnvironment(core, backend, dataDir), "\n") + "\n"
		if err := os.WriteFile(filepath.Join(dir, "service.env"), []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "install.pending"), []byte(`{"start_id":"`+strings.Repeat("a", 32)+`"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if survivingRequest {
			if err := os.WriteFile(filepath.Join(dir, "start-request"), []byte(strings.Repeat("a", 32)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		unit, err := sandbox.manager.Unit(servicehost.UnitSpec{
			Name: "alpha", Executable: binary, Arguments: []string{"service", "run", "--name", "alpha"},
			WorkingDirectory: sandbox.home, Path: serviceUnitPath, HomeDir: sandbox.home, ConfigDir: sandbox.host.ConfigDir,
			StopTimeout: 20 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(sandbox.manager.UnitPath("alpha")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(sandbox.manager.LogFile("alpha")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sandbox.manager.UnitPath("alpha"), unit, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := sandbox.manager.Start(context.Background(), "alpha"); err != nil {
			t.Fatal(err)
		}
		serviceEventually(t, 15*time.Second, "the unconfirmed service to exit", func() bool {
			return sandbox.manager.pid("alpha") == 0
		})
		time.Sleep(500 * time.Millisecond)
		if sandbox.manager.startCount("alpha") != 1 || sandbox.manager.lastExit("alpha") != "exit status 0" {
			t.Fatalf("the unconfirmed service was restarted or failed: starts=%d exit=%q\nlogs: %s",
				sandbox.manager.startCount("alpha"), sandbox.manager.lastExit("alpha"), sandbox.logs("alpha"))
		}
		if core.discoveryRequests.Load() != 0 {
			t.Fatal("the unconfirmed service contacted the platform")
		}
		if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the unconfirmed service opened the data directory: %v", err)
		}
		stdout, _, err := sandbox.command("status", "--name", "alpha", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var status struct {
			Installed  bool   `json:"installed"`
			Incomplete bool   `json:"install_incomplete"`
			Connected  bool   `json:"connected"`
			Reason     string `json:"last_exit_reason"`
		}
		if err := json.Unmarshal([]byte(stdout), &status); err != nil || !status.Installed || !status.Incomplete || status.Connected ||
			!strings.Contains(status.Reason, "incomplete") {
			t.Fatalf("status of an interrupted install = %s %v", stdout, err)
		}
		text, _, err := sandbox.command("status", "--name", "alpha")
		if err != nil || !strings.Contains(text, "incomplete") || !strings.Contains(text, "service uninstall --name alpha") {
			t.Fatalf("status text = %q %v", text, err)
		}
		source := sandbox.envFile(sandbox.httpEnvironment(core, backend, dataDir)...)
		if _, _, err := sandbox.command("install", "--name", "alpha", "--env-file", source); !errors.Is(err, servicehost.ErrInstallIncomplete) ||
			!strings.Contains(err.Error(), "service uninstall --name alpha") {
			t.Fatalf("install over an interrupted install = %v", err)
		}
		if _, _, err := sandbox.command("uninstall", "--name", "alpha"); err != nil {
			t.Fatalf("uninstall of an interrupted install: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "install.pending")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("uninstall left the pending record: %v", err)
		}
		if stdout, stderr, err := sandbox.command("install", "--name", "alpha", "--env-file", source); err != nil || !strings.Contains(stdout, "connected to the platform") {
			t.Fatalf("install after the recovery: %v %q %q\nlogs: %s", err, stdout, stderr, sandbox.logs("alpha"))
		}
	}
}

func diagnosticsKeepValuesOut(t *testing.T, binary string) {
	{
		sandbox := newServiceSandbox(t, binary)
		core := newServiceTestCore(t)
		backend := newServiceBackend(t)
		dataDir := filepath.Join(sandbox.home, "runtime", "canary")
		dir := sandbox.host.ServiceDir("alpha")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		startID := strings.Repeat("c", 32)
		var settings []string
		for _, line := range sandbox.httpEnvironment(core, backend, dataDir) {
			if !strings.HasPrefix(line, "OPENLINKER_AGENT_NODE_HELPER=") {
				settings = append(settings, line)
			}
		}
		lines := strings.Join(append(settings, "OPENLINKER_AGENT_NODE_HELPER="+serviceCanary), "\n") + "\n"
		if err := os.WriteFile(filepath.Join(dir, "service.env"), []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "start-request"), []byte(startID+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, stderr, err := runServiceBinary(t, binary, sandbox.childEnv(), 15*time.Second, "service", "run", "--name", "alpha")
		if err == nil || !strings.Contains(stderr, "configuration") || !strings.Contains(stderr, "--check-config") {
			t.Fatalf("service run with an invalid setting: %v %q", err, stderr)
		}
		if strings.Contains(stderr, serviceCanary) {
			t.Fatalf("the service log received a configured value: %q", stderr)
		}
		documented := documentedCheckCommand(t)
		named := buildTransportFixture(t, "openlinker-agent-node", ".")
		check := exec.Command("/bin/sh", "-c", documented)
		check.Dir = sandbox.home
		check.Env = []string{
			"HOME=" + sandbox.home, "PATH=" + filepath.Dir(named) + string(os.PathListSeparator) + "/usr/bin:/bin",
			"SERVICE_ENV=" + filepath.Join(dir, "service.env"), "OPENLINKER_AGENT_NODE_HELPER=shell-value-must-not-win",
		}
		interactive, err := check.CombinedOutput()
		if err == nil || !strings.Contains(string(interactive), "invalid OPENLINKER_AGENT_NODE_HELPER="+serviceCanary) {
			t.Fatalf("the documented command does not show the full configuration error: %v %s", err, interactive)
		}
		for _, file := range []string{"status.json", "start-" + startID + ".json"} {
			raw, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), serviceCanary) || !strings.Contains(string(raw), `"reason": "configuration_invalid"`) {
				t.Fatalf("%s = %s", file, raw)
			}
		}
		for _, args := range [][]string{{"status", "--name", "alpha"}, {"status", "--name", "alpha", "--json"}, {"status"}, {"status", "--json"}} {
			stdout, stderr, err := sandbox.command(args...)
			if err != nil || strings.Contains(stdout+stderr, serviceCanary) || !strings.Contains(stdout, "configuration") {
				t.Fatalf("%v printed a configured value or no reason: %q %q %v", args, stdout, stderr, err)
			}
		}

		warned := newServiceSandbox(t, binary)
		source := warned.envFile(
			"OPENLINKER_URL="+core.server.URL,
			"OPENLINKER_AGENT_ID="+serviceTestAgentID,
			"OPENLINKER_AGENT_TOKEN="+serviceTestToken,
			"OPENLINKER_AGENT_NODE_DATA_DIR="+filepath.Join(warned.home, "runtime"),
			"OPENLINKER_AGENT_NODE_TRANSPORT=pull",
			"OPENLINKER_AGENT_NODE_ADAPTER=command",
			"OPENLINKER_AGENT_NODE_COMMAND="+serviceCanary,
			"OPENLINKER_AGENT_NODE_HELPER=false",
			"PATH=/opt/"+serviceCanary+"/bin:"+serviceUnitPath,
		)
		stdout, stderr, err := warned.command("install", "--name", "alpha", "--env-file", source)
		if err != nil {
			t.Fatalf("install: %v\nlogs: %s", err, warned.logs("alpha"))
		}
		if !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, "OPENLINKER_AGENT_NODE_COMMAND") {
			t.Fatalf("the install did not warn about the command: %q", stderr)
		}
		if strings.Contains(stdout+stderr, serviceCanary) {
			t.Fatalf("the install printed a configured value: %q %q", stdout, stderr)
		}
	}
}

func documentedCheckCommand(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "background-service.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, `(cd "$HOME" && env -i`)
	if start < 0 {
		t.Fatal("docs/background-service.md does not document how to see the full configuration error")
	}
	end := strings.Index(text[start:], "\n```")
	if end < 0 {
		t.Fatal("the documented command is not inside a fenced block")
	}
	command := text[start : start+end]
	if !strings.Contains(command, "--check-config") || !strings.Contains(command, `"$SERVICE_ENV"`) {
		t.Fatalf("unexpected documented command: %s", command)
	}
	return command
}
