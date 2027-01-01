package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type CodexProvider struct{ Config ProviderConfig }

var codexStartLimit = 2 * time.Minute

func (provider CodexProvider) Run(ctx context.Context, run RunContext) (resultValue openlinker.RuntimeResult, resultErr error) {
	if run.Emit != nil {
		_ = run.Emit("run.message.delta", map[string]any{"text": "Codex is processing the task."})
	}
	config := provider.Config
	if config.SessionIsolation.Enabled() {
		config.Provider = "codex"
	}
	waited, checkErr := recheckChangedClient(ctx, config)
	if checkErr != nil {
		return unverifiedIsolation(ctx, checkErr)
	}
	config, closeSandbox, isolationErr := prepareIsolatedSession(ctx, config, run)
	if isolationErr != nil {
		return openlinker.RuntimeResult{}, isolationErr
	}
	defer func() { resultErr = errors.Join(resultErr, closeSandbox()) }()
	config = providerConfigForDelegationRun(config, run)
	bin := strings.TrimSpace(config.Bin)
	if bin == "" {
		bin = "codex"
	}
	workspace := strings.TrimSpace(config.Workspace)
	if workspace == "" {
		workspace, _ = os.Getwd()
	}
	var packageErr error
	run, packageErr = loadSkillPackages(ctx, run, "codex", workspace, config)
	if packageErr != nil {
		return openlinker.RuntimeResult{}, packageErr
	}
	timeout := config.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout-waited)
	defer cancel()
	// Images and files are fetched outside the provider sandbox, within the provider
	// timeout, before the host-auth permit is held. Cleanup is deferred after
	// the sandbox close, so it runs first.
	images, imageFailure, imageErr := materializeCodexImages(requestCtx, run, workspace, config)
	if imageErr != nil {
		if requestCtx.Err() != nil {
			return openlinker.RuntimeResult{}, codexCanceledResult(requestCtx.Err(), imageErr, timeout)
		}
		return openlinker.RuntimeResult{}, imageErr
	}
	if imageFailure != nil {
		return *imageFailure, nil
	}
	defer func() { resultErr = errors.Join(resultErr, removeCodexImages(images, config)) }()
	sandbox := strings.TrimSpace(config.Sandbox)
	if sandbox == "" {
		sandbox = "read-only"
	}
	releaseAuth, err := acquireHostAuthPermit(requestCtx, config, run.Emit)
	if err != nil {
		return openlinker.RuntimeResult{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, releaseAuth()) }()
	requestCtx, config, err = guardSession(requestCtx, config)
	if err != nil {
		return resourceOutcome(err, err)
	}
	defer func() { resultValue, resultErr = settleSession(requestCtx, config, resultValue, resultErr) }()
	report, allReported := reportInBackground(requestCtx, run.Emit)
	defer allReported()

	sessionNamespace, sessionKey := providerSessionScope("codex", config, run)
	sessions := storedSessions(config, "codex", workspace)
	var remembered providersession.Record
	clientMode := "codex_rpc_v1:" + providerSessionClientMode(config) + skillPackageSessionMode(run)
	if config.SessionReuse && sessionKey != "" {
		if config.sandbox == nil {
			unlock, err := lockSession(requestCtx, sessionNamespace, workspace, sessionKey)
			if err != nil {
				return openlinker.RuntimeResult{}, codexCanceledResult(err, nil, timeout)
			}
			defer unlock()
		}
		if remembered, _, err = loadSessionForClientMode(
			sessions,
			sessionNamespace,
			workspace,
			sessionKey,
			clientMode,
		); err != nil {
			return openlinker.RuntimeResult{}, err
		}
	}
	resumed := remembered.SessionID != ""
	recovered := false
	var observed, summary string
	continued := false
	for attempt := 0; attempt < 2; attempt++ {
		var err error
		observed, summary, continued, err = runCodexRPCTurn(requestCtx, bin, workspace, sandbox, remembered.SessionID,
			buildCodexPrompt(redactCodexInlineImages(runWithSessionHistory(run, remembered), config), config.WebSearch)+images.Instructions(),
			images.Paths(), config.SessionReuse && sessionKey != "", config, report)
		if requestCtx.Err() != nil {
			return openlinker.RuntimeResult{}, codexCanceledResult(requestCtx.Err(), err, timeout)
		}
		if err == nil {
			break
		}
		if codexRecoversMissingSession(remembered.SessionID, attempt, err) {
			if err := deleteSessionID(sessions, sessionNamespace, workspace, sessionKey); err != nil {
				return openlinker.RuntimeResult{}, err
			}
			remembered.SessionID = ""
			recovered = true
			continue
		}
		if errors.Is(err, codexturn.ErrResponseMessageLimit) && config.SessionReuse && sessionKey != "" && observed != "" {
			// Keep the already-executed tool context for an explicit next turn.
			// Do not rotate the attachment or retry the failed request.
			if saveErr := saveSessionForClientMode(sessions, sessionNamespace, workspace, sessionKey, observed, clientMode, remembered.ClientModeGeneration, run); saveErr != nil {
				return openlinker.RuntimeResult{}, errors.Join(err, sessionPersistenceError("Codex", saveErr))
			}
		}
		return codexFailure(err)
	}
	if config.SessionReuse && sessionKey != "" {
		if err := saveSessionForClientMode(sessions, sessionNamespace, workspace, sessionKey, observed, clientMode, remembered.ClientModeGeneration, run); err != nil {
			return openlinker.RuntimeResult{}, sessionPersistenceError("Codex", err)
		}
	}
	result := map[string]any{
		"handled_by": "codex", "codex_sandbox": sandbox,
		"codex_model": modelLabel(config.Model), "summary": summary,
	}
	if config.sandbox != nil {
		result["session_isolation"] = "native"
	}
	if continued {
		result["codex_max_messages_continued"] = true
	}

	if config.SessionReuse && sessionKey != "" {
		result["codex_session_reuse"] = true
		result["codex_session_key_hash"] = sessionKeyHash(sessionNamespace, workspace, sessionKey)
		result["codex_session_resumed"] = resumed
		result["codex_session_recovered"] = recovered
	}
	return openlinker.RuntimeResult{
		Status: "success", Output: result,
		Events: []openlinker.RuntimeEvent{{EventType: "run.message.delta", Payload: map[string]any{"text": summary}}},
	}, nil
}

// A missing saved session is recovered once with a new session, unless the
// failed attempt also left native process cleanup incomplete: a later success
// must not hide that failure.
func codexRecoversMissingSession(sessionID string, attempt int, err error) bool {
	return sessionID != "" && attempt == 0 &&
		errors.Is(err, errCodexSessionMissing) && !errors.Is(err, codexturn.ErrProcessCleanup)
}

func codexCanceledResult(cause, executionErr error, timeout time.Duration) error {
	if errors.Is(executionErr, codexturn.ErrProcessCleanup) {
		return errors.Join(cause, executionErr)
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		return fmt.Errorf("Codex timed out after %s", timeout)
	}
	return cause
}

func codexLaunchConfiguration(config ProviderConfig, sandbox string) []string {
	args := []string{}
	if value := strings.TrimSpace(config.CodexApproval); value != "" {
		args = append(args, "-c", fmt.Sprintf("approval_policy=%q", value))
	}
	if config.WebSearch {
		args = append(args, "-c", `web_search="live"`)
	} else {
		args = append(args, "-c", `web_search="disabled"`)
	}
	if value := strings.TrimSpace(config.CodexBaseURL); value != "" {
		// OpenAI-compatible routers commonly implement the HTTP Responses API
		// without the optional Responses WebSocket transport. Keep the built-in
		// OpenAI provider untouched and describe the router as a native custom
		// provider so Codex does not attempt an unsupported WebSocket upgrade.
		args = append(args,
			"-c", `model_provider="openlinker_proxy"`,
			"-c", `model_providers.openlinker_proxy.name="OpenLinker-compatible provider"`,
			"-c", fmt.Sprintf("model_providers.openlinker_proxy.base_url=%q", value),
			"-c", `model_providers.openlinker_proxy.wire_api="responses"`,
			"-c", `model_providers.openlinker_proxy.supports_websockets=false`,
		)
		if config.codexGatewayKey == "" {
			args = append(args, "-c", `model_providers.openlinker_proxy.env_key="CODEX_API_KEY"`)
		}
	}
	if sandbox == "danger-full-access" {
		// This mode is intended for an external isolation boundary such as the
		// official hardened Provider container. Keep model-spawned commands from
		// inheriting provider credentials even though the Codex process itself
		// needs them to call the configured model endpoint.
		// Leave Code Mode selection to the pinned Codex defaults/model catalog
		// and keep its host available for models that require it for MCP calls.
		// Isolation relies on the external container boundary and tool-specific
		// authorization, not on assumptions about Codex's V8 implementation.
		// The live test's selected host-API checks are regression sentinels,
		// not proof of a sandbox boundary.
		args = append(args,
			"-c", `shell_environment_policy.inherit="none"`,
			"-c", "shell_environment_policy.set="+codexCommandEnvironment(config.Env),
		)
	}
	return args
}

func codexCommandEnvironment(environment []string) string {
	if environment == nil {
		environment = os.Environ()
	}
	values := make(map[string]string, len(environment))
	for _, item := range environment {
		key, value, ok := strings.Cut(item, "=")
		if ok {
			values[key] = value
		}
	}
	safeKeys := []string{
		"PATH", "Path", "PATHEXT",
		"HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH",
		"SYSTEMROOT", "SystemRoot", "WINDIR", "COMSPEC",
		"TMPDIR", "TEMP", "TMP", "LANG",
		"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy",
		"NO_PROXY", "no_proxy", "SSL_CERT_FILE",
	}
	pairs := make([]string, 0, len(safeKeys))
	for _, key := range safeKeys {
		value, ok := values[key]
		if !ok {
			continue
		}
		encoded, _ := json.Marshal(value)
		pairs = append(pairs, key+"="+string(encoded))
	}
	return "{" + strings.Join(pairs, ",") + "}"
}

func modelLabel(model string) string {
	if strings.TrimSpace(model) == "" {
		return "default"
	}
	return strings.TrimSpace(model)
}
