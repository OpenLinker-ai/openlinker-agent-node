package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"golang.org/x/sys/unix"
)

func TestCompiledNodeHidesItsSecretsFromOtherPrograms(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "agent-node")
	build := exec.Command("go", "build", "-mod=readonly", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOWORK=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	contacted := make(chan struct{}, 1)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case contacted <- struct{}{}:
		default:
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer core.Close()
	directory, err := os.MkdirTemp("/tmp", "olnc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	broker, err := net.Listen("unix", filepath.Join(directory, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close()
	const secret = "synthetic-secret-83fd"
	home := t.TempDir()
	environment := []string{
		"PATH=/usr/bin:/bin", "HOME=" + home, "OPENLINKER_URL=" + core.URL, "OPENLINKER_AGENT_NODE_ADAPTER=http", "OPENLINKER_AGENT_NODE_HTTP_URL=http://127.0.0.1:9",
		"OPENLINKER_NODE_ID=22222222-2222-4222-8222-222222222222", "OPENLINKER_AGENT_ID=11111111-1111-4111-8111-111111111111",
		"OPENLINKER_AGENT_NODE_DATA_DIR=" + filepath.Join(home, "state"),
		agentdelegation.SocketEnvironment + "=" + broker.Addr().String(),
		"OPENLINKER_AGENT_TOKEN=" + secret + "-token", "OPENLINKER_AGENT_NODE_HTTP_HEADERS={\"Authorization\":\"" + secret + "-header\"}", "ANTHROPIC_API_KEY=" + secret + "-key",
	}
	for name, arguments := range map[string][]string{"worker": nil, "delegation proxy": {"plugin", "delegation-proxy", "--host", "codex"}} {
		t.Run(name, func(t *testing.T) {
			command := exec.Command(binary, arguments...)
			command.Env = environment
			var diagnostics bytes.Buffer
			command.Stdout, command.Stderr = &diagnostics, &diagnostics
			hold, input, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			command.Stdin = hold
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			_ = hold.Close()
			ended := make(chan error, 1)
			go func() { ended <- command.Wait() }()
			defer func() {
				_ = command.Process.Kill()
				<-ended
			}()
			if arguments == nil {
				select {
				case <-contacted:
				case <-time.After(20 * time.Second):
					t.Fatalf("the Node never contacted the platform: %s", diagnostics.String())
				}
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				seen, err := unix.SysctlRaw("kern.procargs2", command.Process.Pid)
				if err != nil {
					t.Fatalf("the Node ended early: %v", err)
				}
				if bytes.Contains(seen, []byte("PATH=/usr/bin:/bin")) && !bytes.Contains(seen, []byte(secret)) {
					return
				}
				if arguments == nil || time.Now().After(deadline) {
					t.Fatalf("other programs see %d secrets of the Node", bytes.Count(seen, []byte(secret)))
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestInstalledServiceHidesItsSecretsFromOtherPrograms(t *testing.T) {
	sandbox := newServiceSandbox(t, buildTransportFixture(t, "agent-node", "."))
	const inherited = "synthetic-secret-91ce"
	sandbox.extraEnv = []string{"ANTHROPIC_API_KEY=" + inherited}
	core := newServiceTestCore(t)
	backend := newServiceBackend(t)
	source := sandbox.envFile(sandbox.httpEnvironment(core, backend, filepath.Join(sandbox.home, "runtime"))...)
	if _, stderr, err := sandbox.command("install", "--name", "quiet", "--env-file", source); err != nil {
		t.Fatalf("install: %v\nstderr: %s\nlogs: %s", err, stderr, sandbox.logs("quiet"))
	}
	seen, err := unix.SysctlRaw("kern.procargs2", sandbox.manager.pid("quiet"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(seen, []byte("HOME="+sandbox.home)) {
		t.Fatal("the environment of the service is not readable at all, so this test proves nothing")
	}
	for name, secret := range map[string]string{"platform token": serviceTestToken, "inherited key": inherited} {
		if bytes.Contains(seen, []byte(secret)) {
			t.Errorf("other programs see the %s of the service", name)
		}
	}
}
