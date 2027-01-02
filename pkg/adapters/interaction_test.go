package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestInstalledProviderInteractions(t *testing.T) {
	providertest.InstalledInteractions(t, func(t *testing.T, c providertest.InteractionCase) (openlinker.RuntimeResult, error) {
		config := ProviderConfig{Provider: c.Name, Bin: c.Bin, Model: c.Model, DelegationProxyBin: c.Proxy, Workspace: c.Workspace, Timeout: 30 * time.Second,
			SessionReuse: true, SessionStore: filepath.Join(t.TempDir(), "sessions.json"), Env: c.Env, EnvAllowlist: []string{"ANTHROPIC_BASE_URL", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "CLAUDE_CODE_TMPDIR"},
			Sandbox: "read-only", CodexApproval: "never", Permission: "dontAsk"}
		if c.Name == "codex" {
			config.CodexBaseURL = c.URL
		}
		provider, err := NewProvider(config)
		if err != nil {
			t.Fatal(err)
		}
		return provider.Run(context.Background(), RunContext{RunID: c.RunID, AgentID: "55555555-5555-4555-8555-555555555555",
			Authority: &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "local-user"}, Conversation: &ConversationContext{Source: "core", SessionKey: "conversation", CurrentRunID: c.RunID},
			MCPSnapshot: c.Snapshot, Interactions: c.Callbacks.Interactions, CallAgent: c.Callbacks.CallAgent, ReadDelegatedRun: c.Callbacks.ReadRun, Emit: c.Emit, Input: map[string]any{"prompt": "exercise controlled interactions"}})
	})
}

type questionOnlyProvider struct {
	t      *testing.T
	config ProviderConfig
}

func (p questionOnlyProvider) Run(ctx context.Context, run RunContext) (openlinker.RuntimeResult, error) {
	if run.DelegationSocket == "" {
		return openlinker.RuntimeResult{}, errors.New("no question transport")
	}
	effective := providerConfigForDelegationRun(p.config, run)
	if effective.SessionReuse {
		p.t.Error("private question left session reusable")
	}
	args := codexDelegationMCPArguments(effective)
	if !strings.Contains(strings.Join(args, " "), "ask_user") {
		p.t.Error("missing Codex question allowlist")
	}
	if !strings.Contains(strings.Join(claudeArguments(effective, "dontAsk", ""), " "), "mcp__openlinker_delegation__ask_user") {
		p.t.Error("missing Claude question allowlist")
	}
	socket, err := net.Dial("unix", run.DelegationSocket)
	if err != nil {
		return openlinker.RuntimeResult{}, err
	}
	defer socket.Close()
	if err = json.NewEncoder(socket).Encode(map[string]any{"jsonrpc": "2.0", "method": "tools/list", "id": 1}); err != nil {
		return openlinker.RuntimeResult{}, err
	}
	var response json.RawMessage
	if err = json.NewDecoder(socket).Decode(&response); err != nil {
		return openlinker.RuntimeResult{}, err
	}
	if !strings.Contains(string(response), "ask_user") || strings.Contains(string(response), "delegate_agent") {
		p.t.Error("incorrect tools offered")
	}
	return openlinker.RuntimeResult{Status: "success"}, nil
}

func TestInteractionQuestionOnlyProvider(t *testing.T) {
	proxy := filepath.Join(t.TempDir(), "test-host")
	providertest.WriteMCPFixture(t, proxy, "codex")
	config := ProviderConfig{Provider: "codex", SessionReuse: true, DelegationProxyBin: proxy}
	provider, err := withDelegation(questionOnlyProvider{t, config}, config)
	if err != nil {
		t.Fatal(err)
	}
	interaction := agentdelegation.Interactions{Policy: openlinker.RuntimeInteractionPolicy{Mode: "configured", Version: 1, CanWait: true, Question: true, BoundMCP: "fixed", SandboxTool: "fixed"},
		Request: func(context.Context, openlinker.RuntimeInteractionRequest) (openlinker.RuntimeInteractionResult, error) {
			return openlinker.RuntimeInteractionResult{}, errors.New("unexpected callback")
		}}
	run := RunContext{RunID: "33333333-3333-4333-8333-333333333333", Authority: &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "private"}, Interactions: interaction}
	result, err := provider.Run(context.Background(), run)
	if err != nil || result.Error != nil {
		t.Fatalf("question-only provider failed: %v %v", result.Error, err)
	}
	run.Authority = nil
	if result, err = provider.Run(context.Background(), run); err == nil && result.Error == nil {
		t.Error("untrusted question-only provider accepted")
	}
	run.Authority = &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "caller"}
	run.Interactions.Request = nil
	if result, err = provider.Run(context.Background(), run); err == nil && result.Error == nil {
		t.Error("missing interaction callback accepted")
	}
}

func TestInstalledIsolatedInteractions(t *testing.T) {
	if err := sessionsandbox.CheckOutsideGitWorktree(t.TempDir()); err != nil {
		t.Skip(err)
	}
	providertest.InstalledInteractions(t, func(t *testing.T, c providertest.InteractionCase) (openlinker.RuntimeResult, error) {
		config := isolationConfig(t, c.Name)
		config.Bin = c.Bin
		config.Model = c.Model
		config.Env = c.Env
		config.DelegationProxyBin = c.Proxy
		if c.Name == "codex" {
			model := "model_provider=\"fixture\"\n[model_providers.fixture]\nname=\"fixture\"\nbase_url=" + jsonString(c.URL) + "\nwire_api=\"responses\"\nenv_key=\"CODEX_API_KEY\"\nsupports_websockets=false\n"
			if err := os.WriteFile(filepath.Join(c.Home, ".codex", "config.toml"), []byte(model), 0600); err != nil {
				t.Fatal(err)
			}
		}
		provider, err := NewProvider(config)
		if err != nil {
			t.Fatal(err)
		}
		return provider.Run(context.Background(), RunContext{RunID: c.RunID, AgentID: "55555555-5555-4555-8555-555555555555",
			Authority: &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "local-user"}, Conversation: &ConversationContext{Source: "core", SessionKey: "conversation", CurrentRunID: c.RunID},
			MCPSnapshot: c.Snapshot, Interactions: c.Callbacks.Interactions, CallAgent: c.Callbacks.CallAgent, ReadDelegatedRun: c.Callbacks.ReadRun, Emit: c.Emit, Input: map[string]any{"prompt": "exercise controlled interactions"}})
	})
}
