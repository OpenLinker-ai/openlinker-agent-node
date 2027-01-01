package adapters

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const sellerModelKey = "seller-model-key-91c4"

var fixtureAgentProgram struct {
	sync.Once
	directory, path string
	err             error
}

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "plugin" {
		os.Exit(actAsTransportHost(os.Args[2:]))
	}
	code := m.Run()
	if fixtureAgentProgram.directory != "" {
		_ = os.RemoveAll(fixtureAgentProgram.directory)
	}
	os.Exit(code)
}

func actAsTransportHost(arguments []string) int {
	if arguments[0] == "capabilities" {
		fmt.Println(`{"protocol":"openlinker.agent-host.v1","browser_proxy":false,"delegation_proxy":true}`)
		return 0
	}
	if strings.Join(arguments, " ") != "delegation-proxy --host acp" {
		return 2
	}
	if err := agentdelegation.Proxy(context.Background(), os.Stdin, os.Stdout, os.Getenv(agentdelegation.SocketEnvironment)); err != nil {
		return 1
	}
	return 0
}

func fixtureAgent(t *testing.T) string {
	t.Helper()
	if prepared := os.Getenv("OPENLINKER_TEST_ACP_AGENT_BIN"); prepared != "" {
		return prepared
	}
	program := &fixtureAgentProgram
	program.Do(func() {
		if program.directory, program.err = os.MkdirTemp("", "acp-fixture-"); program.err != nil {
			return
		}
		program.path = filepath.Join(program.directory, "acp-agent")
		if output, err := exec.Command("go", "build", "-o", program.path, "./testdata/acp-agent").CombinedOutput(); err != nil {
			program.err = fmt.Errorf("%w: %s", err, output)
			return
		}
		if output, err := exec.Command(program.path, "--acp").CombinedOutput(); err != nil {
			program.err = fmt.Errorf("%w: %s", err, output)
		}
	})
	if program.err != nil {
		t.Fatal(program.err)
	}
	return program.path
}

type modelRequest struct{ path, key, body string }

type modelService struct {
	*httptest.Server
	mu        sync.Mutex
	requests  []modelRequest
	reply     http.HandlerFunc
	keyHeader string
}

func newModelService(t *testing.T, reply http.HandlerFunc) *modelService {
	t.Helper()
	service := &modelService{reply: reply, keyHeader: "X-Fixture-Key"}
	service.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		service.mu.Lock()
		service.requests = append(service.requests, modelRequest{path: r.URL.Path, key: r.Header.Get(service.keyHeader), body: string(body)})
		reply := service.reply
		service.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if reply != nil {
			reply(w, r)
			return
		}
		_, _ = io.WriteString(w, "model answer")
	}))
	t.Cleanup(service.Close)
	return service
}

func (service *modelService) answer(reply http.HandlerFunc) {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.reply = reply
}

func (service *modelService) seen() []modelRequest {
	service.mu.Lock()
	defer service.mu.Unlock()
	return append([]modelRequest(nil), service.requests...)
}

func fixtureDefinition(t *testing.T, service string, arguments ...string) *acpagent.Definition {
	t.Helper()
	return &acpagent.Definition{
		ID: "fixture", Name: "Fixture Agent", Command: fixtureAgent(t), Args: append([]string{"--acp", "--log", "rpc.log"}, arguments...),
		ModelArgs: []string{"--model", "{model}"}, VersionArgs: []string{"--version"}, MinimumVersion: "1.4.0", InstallHint: "npm install -g fixture-agent",
		Env: map[string]string{"FIXTURE_SETTING": "always"}, IsolatedEnv: map[string]string{"FIXTURE_SANDBOXED": "yes"},
		ModelAccess: &acpagent.ModelAccess{
			APIKeyEnv: "FIXTURE_MODEL_KEY", BaseURLEnv: "FIXTURE_MODEL_URL", Upstream: service, AuthHeader: "X-Fixture-Key",
			AuthErrors: []string{"FIXTURE_KEY_INVALID"}, UsageErrors: []string{"fixture credit"},
			Routes: []acpagent.Route{{Method: "POST", Path: "/v1/generate"}},
		},
	}
}

func requireAgentSandbox(t *testing.T) {
	t.Helper()
	if err := agentsandbox.Available(t.Context()); err != nil {
		t.Skip(err)
	}
}

func agentConfig(t *testing.T, service string, arguments ...string) ProviderConfig {
	t.Helper()
	requireAgentSandbox(t)
	return fixtureAgentConfig(t, service, arguments...)
}

func fixtureAgentConfig(t *testing.T, service string, arguments ...string) ProviderConfig {
	t.Helper()
	config := isolationConfig(t, "acp")
	config.ACPAgent = fixtureDefinition(t, service, arguments...)
	config.ACPAPIKey = sellerModelKey
	return config
}

func shortenStartLimits(t *testing.T, limit time.Duration) {
	t.Helper()
	agent, codex := agentStartLimit, codexStartLimit
	agentStartLimit, codexStartLimit = limit, limit
	t.Cleanup(func() { agentStartLimit, codexStartLimit = agent, codex })
}

type step map[string]any

func instructed(run RunContext, steps ...step) RunContext {
	raw, err := json.Marshal(steps)
	if err != nil {
		panic(err)
	}
	run.Input = "fixture_script=" + base64.StdEncoding.EncodeToString(raw)
	return run
}

type recordedEvents struct {
	mu     sync.Mutex
	kinds  []string
	values []any
}

func (events *recordedEvents) record(kind string, payload any) error {
	events.mu.Lock()
	defer events.mu.Unlock()
	events.kinds, events.values = append(events.kinds, kind), append(events.values, payload)
	return nil
}

func (events *recordedEvents) of(kind string) []any {
	events.mu.Lock()
	defer events.mu.Unlock()
	var found []any
	for index, name := range events.kinds {
		if name == kind {
			found = append(found, events.values[index])
		}
	}
	return found
}

func runAgent(t *testing.T, config ProviderConfig, run RunContext) (openlinker.RuntimeResult, error) {
	t.Helper()
	provider, err := NewProvider(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	return provider.Run(ctx, run)
}

func deliver(t *testing.T, config ProviderConfig, run RunContext) map[string]any {
	t.Helper()
	result, err := runAgent(t, config, run)
	if err != nil || result.Error != nil || result.Status != "success" {
		t.Fatalf("the agent did not deliver: %v %q %+v", err, result.Status, result.Error)
	}
	return result.Output.(map[string]any)
}

type selfDescription struct {
	Session     string   `json:"session"`
	Turns       int      `json:"turns"`
	CWD         string   `json:"cwd"`
	Home        string   `json:"home"`
	Model       string   `json:"model"`
	Environment []string `json:"environment"`
	Servers     []string `json:"servers"`
	Prompt      string   `json:"prompt"`
	Arguments   []string `json:"arguments"`
}

func described(t *testing.T, output map[string]any) selfDescription {
	t.Helper()
	summary := output["summary"].(string)
	var description selfDescription
	if err := json.Unmarshal([]byte(summary[max(0, strings.Index(summary, `{"arguments":`)):]), &description); err != nil {
		t.Fatalf("%v: %s", err, summary)
	}
	return description
}
