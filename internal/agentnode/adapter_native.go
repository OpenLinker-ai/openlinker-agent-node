package agentnode

import (
	"context"
	"fmt"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agenthost"
	"sync"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/skillpackages"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

// NativeAdapter embeds the canonical Codex/Claude/ACP execution backend. Agent Node
// owns hosting and SDK lifecycle, and never reimplements a provider protocol.
type NativeAdapter struct {
	Config         agentexec.ProviderConfig
	APIKeyFile     string
	once           sync.Once
	provider       agentexec.Provider
	providerErr    error
	configOnce     sync.Once
	preparedConfig agentexec.ProviderConfig
	configErr      error
	limitations    []string
}

func (adapter *NativeAdapter) configuration() (agentexec.ProviderConfig, error) {
	adapter.configOnce.Do(func() {
		adapter.preparedConfig, adapter.configErr = prepareNativeCredentials(adapter.Config)
		if adapter.configErr == nil {
			adapter.preparedConfig, adapter.configErr = prepareAgentKey(adapter.preparedConfig, adapter.APIKeyFile)
		}
	})
	return adapter.preparedConfig, adapter.configErr
}

// Configuration is fixed for the adapter lifetime. Reuse the provider (and its
// verified transport host) across Attempts; per-Attempt state stays in Run.
func (adapter *NativeAdapter) backend() (agentexec.Provider, error) {
	adapter.once.Do(func() {
		config, err := adapter.configuration()
		if err != nil {
			adapter.providerErr = err
			return
		}
		adapter.provider, adapter.providerErr = agentexec.NewProvider(config)
	})
	return adapter.provider, adapter.providerErr
}

func (adapter *NativeAdapter) Preflight(ctx context.Context) error {
	config, err := adapter.configuration()
	if err != nil {
		return err
	}
	if adapter.limitations, err = agentexec.VerifySessionIsolation(ctx, config); err != nil {
		return err
	}
	if _, err := agentexec.CheckProviderCLI(ctx, config); err != nil {
		return err
	}
	if len(config.DelegationTargets) == 0 {
		if _, err = agenthost.Resolve(ctx, config.DelegationProxyBin, "delegation_proxy"); err != nil {
			return fmt.Errorf("MCP delivery preflight: delegation proxy unavailable: %w", err)
		}
	}
	if err = agentdelegation.CheckBrokerRoot(config.DelegationBrokerRoot); err != nil {
		return fmt.Errorf("MCP delivery preflight: private broker unavailable: %w", err)
	}
	_, err = adapter.backend()
	return err
}

func (adapter *NativeAdapter) IsolationLimitations() []string { return adapter.limitations }

func (adapter *NativeAdapter) UncheckedLogin() string {
	config, err := adapter.configuration()
	if err != nil || !agentexec.UsesUncheckedLogin(config) {
		return ""
	}
	return config.ACPAgent.Name
}

func (adapter *NativeAdapter) RuntimeFeatures() []string {
	features := skillpackages.Features(adapter.Config.Provider)
	// Startup preflight fails explicitly; transient failures must not shrink an enrolled feature set.
	features = append(features, agentdelegation.Feature, openlinker.RuntimeDelegatedRunReadFeature)
	if adapter.Config.SessionIsolation.Enabled() {
		features = append(features, sessionsandbox.Feature)
	}
	return features
}

func (adapter *NativeAdapter) StopLeftovers(ctx context.Context) (int, error) {
	return sessionsandbox.StopLeftovers(ctx, adapter.Config.SessionIsolation)
}

func (adapter *NativeAdapter) MaintainSessions(ctx context.Context) (sessionsandbox.MaintenanceReport, error) {
	return sessionsandbox.Maintain(ctx, adapter.Config.SessionIsolation)
}

func (adapter *NativeAdapter) Run(ctx context.Context, input any, run RunContext) (any, error) {
	provider, err := adapter.backend()
	if err != nil {
		return nil, err
	}
	native := agentexec.RunContext{
		MCPSnapshot:     run.MCPSnapshot,
		PackageSnapshot: run.PackageSnapshot,
		RunID:           run.RunID, AgentID: run.AgentID, Input: input,
		Metadata: map[string]any(run.Metadata), A2A: map[string]any(run.A2A),
		AttemptDeadlineAt: run.AttemptDeadlineAt, RunDeadlineAt: run.RunDeadlineAt, Authority: run.Authority,
		ReadDelegatedRun: run.ReadDelegatedRun,
		Emit: func(eventType string, payload any) error {
			if run.emitChecked != nil {
				return run.emitChecked(eventType, payload)
			}
			if run.Emit != nil {
				run.Emit(eventType, payload)
			}
			return nil
		},
	}
	if run.Conversation != nil && run.Conversation.Source == "core" {
		native.Conversation = run.Conversation
	}
	if run.CallAgent != nil {
		native.CallAgent = func(ctx context.Context, target string, input any, options openlinker.RuntimeCallOptions) (any, error) {
			return run.CallAgent(ctx, target, input, CallAgentOptions{
				IdempotencyKey: options.IdempotencyKey, Reason: options.Reason, Metadata: options.Metadata,
			})
		}
	}
	result, err := provider.Run(ctx, native)
	if err != nil {
		return nil, err
	}
	output := AdapterResult{Status: result.Status, Output: result.Output}
	if value, ok := output.Output.(map[string]any); ok {
		output.Output = JSONMap(value)
	}
	for _, event := range result.Events {
		output.Events = append(output.Events, RunEvent{EventType: event.EventType, Payload: event.Payload})
	}
	if result.Error != nil {
		output.Error = &AgentError{Code: result.Error.Code, Message: result.Error.Message}
	}
	return output, nil
}
