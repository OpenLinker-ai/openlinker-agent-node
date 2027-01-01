//go:build darwin || linux

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

	"github.com/OpenLinker-ai/openlinker-agent-node/internal/agentnode"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const syntheticModelKey = "synthetic-private-model-key"

func writePrivate(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCompiledConfigurationCheckDescribesAnACPAgent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("native configuration requires a non-root user")
	}
	binary := buildTransportFixture(t, "agent-node", ".")
	workspace := t.TempDir()
	run := func(extra ...string) (string, string, error) {
		command := exec.Command(binary, "--check-config")
		command.Dir = workspace
		command.Env = append(append(transportEnv(t), "OPENLINKER_URL=https://private-core.example", "OPENLINKER_AGENT_NODE_ADAPTER=acp",
			"OPENLINKER_AGENT_NODE_SESSION_ROOT="+filepath.Join(workspace, "sessions"), "GEMINI_API_KEY="+syntheticModelKey), extra...)
		var stdout, stderr strings.Builder
		command.Stdout, command.Stderr = &stdout, &stderr
		err := command.Run()
		return stdout.String(), stderr.String(), err
	}
	report, diagnostics, err := run("OPENLINKER_AGENT_NODE_ACP_AGENT=gemini", "OPENLINKER_AGENT_NODE_ACP_BIN="+filepath.Join(workspace, "agent-must-not-run"))
	if err != nil || diagnostics != "" || !strings.Contains(report, `"provider":"acp","agent":"gemini","session_isolation":"native"`) {
		t.Fatalf("%v %s %s", err, report, diagnostics)
	}
	for _, private := range []string{workspace, syntheticModelKey, "private-core"} {
		if strings.Contains(report, private) {
			t.Fatal("the report contains private configuration")
		}
	}
	if entries, err := os.ReadDir(workspace); err != nil || len(entries) != 0 {
		t.Fatalf("the check created files or started the agent: %v %v", entries, err)
	}
	if report, diagnostics, err := run(); err == nil || report != "" || !strings.Contains(diagnostics, "OPENLINKER_AGENT_NODE_ACP_AGENT") || !strings.Contains(diagnostics, "gemini") {
		t.Fatalf("a missing agent was not explained: %v %s %s", err, report, diagnostics)
	}
}

func TestCompiledNodeConnectsToolsToASandboxedACPAgent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("native isolation requires a non-root user")
	}
	if err := agentsandbox.Available(t.Context()); err != nil {
		t.Skip(err)
	}
	host := buildTransportFixture(t, "agent-node", ".")
	agent := buildTransportFixture(t, "acp-agent", "../../pkg/adapters/testdata/acp-agent")
	var received sync.Map
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Store(r.Header.Get("X-Fixture-Key")+" "+r.URL.Path, true)
		_, _ = io.WriteString(w, "model answer")
	}))
	defer service.Close()
	definition, err := json.Marshal(map[string]any{
		"id": "fixture", "name": "Fixture Agent", "command": agent, "args": []string{"--acp"}, "version_args": []string{"--version"}, "minimum_version": "1.4.0",
		"model_access": map[string]any{
			"api_key_env": "FIXTURE_MODEL_KEY", "base_url_env": "FIXTURE_MODEL_URL", "upstream": service.URL, "auth_header": "X-Fixture-Key",
			"routes": []map[string]string{{"method": "POST", "path": "/v1/generate"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]string{
		"OPENLINKER_URL": "https://core.example", "OPENLINKER_AGENT_NODE_ADAPTER": "acp",
		"OPENLINKER_AGENT_NODE_ACP_AGENT_FILE":   writePrivate(t, "agent.json", string(definition)),
		"OPENLINKER_AGENT_NODE_ACP_API_KEY_FILE": writePrivate(t, "key", syntheticModelKey+"\n"),
		"OPENLINKER_AGENT_NODE_SESSION_ROOT":     filepath.Join(t.TempDir(), "sessions"), "OPENLINKER_AGENT_NODE_DELEGATION_PROXY_BIN": host,
	}
	t.Setenv("HOME", t.TempDir())
	node, err := agentnode.NewFromLookup(func(name string) string { return settings[name] })
	if err != nil {
		t.Fatal(err)
	}
	adapter := node.Adapter.(*agentnode.NativeAdapter)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := adapter.Preflight(ctx); err != nil {
		t.Fatal(err)
	}
	tool := agentdelegation.BoundTool{
		BindingID: transportParent, TargetID: transportTarget, Digest: strings.Repeat("a", 64), Name: "mcp_22222222222242228222222222222222",
		Title: "Lookup", InputSchema: map[string]any{"type": "object"},
	}
	script, err := json.Marshal([]map[string]any{
		{"model": map[string]any{"path": "/v1/generate"}},
		{"call_tool": map[string]any{"name": tool.Name, "arguments": map[string]any{"arguments": map[string]any{"text": "lookup"}, "request_key": "one"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	callbacks := successfulDelegationCallbacks(nil)
	result, err := adapter.Run(ctx, "fixture_script="+base64.StdEncoding.EncodeToString(script), agentnode.RunContext{
		RunID: transportParent, AgentID: "44444444-4444-4444-8444-444444444444", Authority: &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "caller"},
		Conversation: &agentnode.ConversationContext{Source: "core", SessionKey: "conversation", CurrentRunID: transportParent},
		MCPSnapshot:  agentdelegation.BoundSnapshot{Schema: 1, Tools: []agentdelegation.BoundTool{tool}}, ReadDelegatedRun: callbacks.ReadRun,
		CallAgent: func(ctx context.Context, target string, input any, options agentnode.CallAgentOptions) (any, error) {
			return callbacks.CallAgent(ctx, target, input, openlinker.RuntimeCallOptions{IdempotencyKey: options.IdempotencyKey})
		},
	})
	encoded, _ := json.Marshal(result)
	if err != nil || !strings.Contains(string(encoded), "delegated result") || !strings.Contains(string(encoded), `"session_isolation":"native"`) || strings.Contains(string(encoded), syntheticModelKey) {
		t.Fatalf("%v %s", err, encoded)
	}
	if _, reached := received.Load(syntheticModelKey + " /v1/generate"); !reached {
		t.Fatal("the model service was not asked with the seller's key")
	}
}
