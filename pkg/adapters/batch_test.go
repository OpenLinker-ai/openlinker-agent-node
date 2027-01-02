package adapters

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestNextInstalledBatch(t *testing.T) {
	providertest.InstalledBatch(t, func(t *testing.T, h providertest.NextHostConfig, cb agentdelegation.Callbacks) (openlinker.RuntimeResult, error) {
		config := ProviderConfig{Provider: h.Provider, Bin: h.Bin, Model: h.Model, Workspace: h.Workspace,
			DelegationProxyBin: h.Proxy, DelegationBatch: true, DelegationTargets: h.Targets, SessionReuse: true, SessionStore: filepath.Join(t.TempDir(), "legacy-session.json"),
			Sandbox: "read-only", CodexApproval: "never", Permission: "dontAsk", Timeout: 50 * time.Second}
		if h.Provider == "codex" {
			config.CodexBaseURL = h.ModelBase
		}
		provider, err := NewProvider(config)
		if err != nil {
			t.Fatal(err)
		}
		const runID = "11111111-1111-4111-8111-111111111111"
		return provider.Run(t.Context(), RunContext{RunID: runID, AgentID: "55555555-5555-4555-8555-555555555555",
			Authority:    &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "test-scope", ExecutionProfile: "standard"},
			Conversation: &ConversationContext{Source: "core", SessionKey: "ordinary", CurrentRunID: runID},
			Batches:      cb.Batches, CallAgent: cb.CallAgent, ReadDelegatedRun: cb.ReadRun, Input: map[string]any{"message": "execute the exact approved batch"}})
	})
}

func TestNextBatchProviderAllowsOnlyVerifiedAssignment(t *testing.T) {
	cfg := ProviderConfig{Provider: "codex", DelegationBatch: true, SessionReuse: true, DelegationTargets: []string{"22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"}}
	cb := agentdelegation.Batches{
		Delegate: func(context.Context, openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
			return nil, context.Canceled
		},
		Get: func(context.Context, string, int64) (*openlinker.RuntimeDelegatedBatch, error) {
			return nil, context.Canceled
		},
		Wait: func(context.Context, string, int64, int64) (*openlinker.RuntimeDelegatedBatch, error) {
			return nil, context.Canceled
		},
	}
	for _, authorized := range []bool{false, true} {
		run := RunContext{DelegationSocket: "/local/attempt.sock", DelegationProxyBin: "/local/proxy"}
		if authorized {
			run.Batches = cb
		}
		effective := providerConfigForDelegationRun(cfg, run)
		codex := strings.Join(codexDelegationMCPArguments(effective), " ")
		claude := strings.Join(claudeArguments(effective, "dontAsk", ""), " ")
		for _, name := range []string{"delegate_batch", "get_delegated_batch", "wait_delegated_batch"} {
			if strings.Contains(codex, name) != authorized || strings.Contains(claude, "mcp__openlinker_delegation__"+name) != authorized {
				t.Error("native allowlist not attempt-scoped", name)
			}
		}
		if !strings.Contains(codex, "delegate_agent") || !strings.Contains(claude, "delegate_agent") || effective.SessionReuse == authorized {
			t.Error("ordinary policy lost or protected provider session reused")
		}
	}
	run := RunContext{Batches: cb}
	if _, err := (delegationProvider{config: cfg}).Run(t.Context(), run); err == nil {
		t.Fatal("untrusted batch callbacks")
	}
	cfg.DelegationBatch = false
	run.Authority = &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "caller", ExecutionProfile: "standard"}
	if _, err := (delegationProvider{config: cfg}).Run(t.Context(), run); err == nil {
		t.Fatal("disabled host accepted protected task")
	}
}
