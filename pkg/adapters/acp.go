package adapters

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type ACPProvider struct{ Config ProviderConfig }

func (provider ACPProvider) Run(ctx context.Context, run RunContext) (resultValue openlinker.RuntimeResult, resultErr error) {
	config := provider.Config
	config.Provider = "acp"
	if err := validateAgentSettings(config); err != nil {
		return openlinker.RuntimeResult{}, err
	}
	name := config.ACPAgent.Name
	if run.Emit != nil {
		_ = run.Emit("run.message.delta", map[string]any{"text": name + " is processing the task."})
	}
	waited, err := recheckChangedClient(ctx, config)
	if err != nil {
		return unverifiedIsolation(ctx, err)
	}
	config, closeSession, err := prepareIsolatedSession(ctx, config, run)
	if err != nil {
		return openlinker.RuntimeResult{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, closeSession()) }()
	config = providerConfigForDelegationRun(config, run)
	workspace, err := filepath.Abs(strings.TrimSpace(config.Workspace))
	if err != nil {
		return openlinker.RuntimeResult{}, errors.New("the agent workspace cannot be located")
	}
	if run, err = loadSkillPackages(ctx, run, "acp", workspace, config); err != nil {
		return openlinker.RuntimeResult{}, err
	}
	timeout := config.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout-waited)
	defer cancel()
	requestCtx, config, err = guardSession(requestCtx, config)
	if err != nil {
		return resourceOutcome(err, err)
	}
	defer func() { resultValue, resultErr = settleSession(requestCtx, config, resultValue, resultErr) }()
	report, allReported := reportInBackground(requestCtx, run.Emit)
	defer allReported()
	agent, err := prepareAgent(config, workspace, config.ACPAPIKey, config.ACPMaxModelRequests)
	if err != nil {
		return openlinker.RuntimeResult{}, err
	}
	defer agent.close()

	memory, err := recallAgentSession(requestCtx, config, run, workspace)
	if err != nil {
		return agent.failure(requestCtx, timeout, err)
	}
	defer memory.unlock()
	turn, err := agent.turn()
	if err != nil {
		return openlinker.RuntimeResult{}, err
	}
	turn.SessionID, turn.Progress = memory.remembered.SessionID, agentProgress(report)
	turn.Prompt = func(resumed bool) string { return buildPrompt(name, memory.unseen(run, resumed)) }
	answer, err := acpturn.Run(requestCtx, turn)
	if err != nil {
		if canContinueLater(err) {
			if saveErr := memory.keep(answer, run); saveErr != nil {
				return openlinker.RuntimeResult{}, errors.Join(err, sessionPersistenceError(name, saveErr))
			}
		}
		return agent.failure(requestCtx, timeout, err)
	}
	if err := memory.keep(answer, run); err != nil {
		return openlinker.RuntimeResult{}, sessionPersistenceError(name, err)
	}
	result := map[string]any{"handled_by": "acp", "acp_agent": config.ACPAgent.ID, "acp_model": modelLabel(config.Model), "summary": answer.Answer}
	if config.sandbox != nil {
		result["session_isolation"] = "native"
	} else {
		result["acp_permission"] = permissionReject
		if turn.AllowTools {
			result["acp_permission"] = permissionAllow
		}
	}
	if memory.key != "" {
		result["acp_session_reuse"] = answer.CanResume
		result["acp_session_key_hash"] = sessionKeyHash(memory.namespace, workspace, memory.key)
		result["acp_session_resumed"] = memory.remembered.SessionID != ""
		result["acp_session_recovered"] = answer.Recovered
	}
	return openlinker.RuntimeResult{
		Status: "success", Output: result,
		Events: []openlinker.RuntimeEvent{{EventType: "run.message.delta", Payload: map[string]any{"text": answer.Answer}}},
	}, nil
}

type agentMemory struct {
	sessions                        providersession.File
	remembered                      providersession.Record
	namespace, workspace, key, mode string
	unlock                          func()
}

func recallAgentSession(ctx context.Context, config ProviderConfig, run RunContext, workspace string) (agentMemory, error) {
	namespace, key := providerSessionScope("acp:"+config.ACPAgent.ID, config, run)
	memory := agentMemory{
		sessions: storedSessions(config, "acp", workspace), namespace: namespace, workspace: workspace, unlock: func() {},
		mode: "acp_v1:" + config.ACPAgent.ID + ":" + providerSessionClientMode(config) + skillPackageSessionMode(run),
	}
	if !config.SessionReuse || key == "" {
		return memory, nil
	}
	memory.key = key
	if config.sandbox == nil {
		unlock, err := lockSession(ctx, namespace, workspace, key)
		if err != nil {
			return memory, err
		}
		memory.unlock = unlock
	}
	remembered, _, err := loadSessionForClientMode(memory.sessions, namespace, workspace, key, memory.mode)
	if err != nil {
		memory.unlock()
	}
	memory.remembered = remembered
	return memory, err
}

func (memory agentMemory) unseen(run RunContext, resumed bool) RunContext {
	if !resumed {
		memory.remembered.SessionID = ""
	}
	return runWithSessionHistory(run, memory.remembered)
}

func (memory agentMemory) keep(answer acpturn.Result, run RunContext) error {
	if memory.key == "" {
		return nil
	}
	if !answer.CanResume {
		if memory.remembered.SessionID == "" {
			return nil
		}
		return deleteSessionID(memory.sessions, memory.namespace, memory.workspace, memory.key)
	}
	return saveSessionForClientMode(memory.sessions, memory.namespace, memory.workspace, memory.key, answer.SessionID, memory.mode, memory.remembered.ClientModeGeneration, run)
}

func agentProgress(emit func(string, any) error) func(kind, phase string) {
	if emit == nil {
		return nil
	}
	return func(kind, phase string) {
		_ = emit("run.status.changed", map[string]any{"provider": "acp", "status": "provider_tool_" + phase, "phase": phase, "tool_kind": kind})
	}
}
