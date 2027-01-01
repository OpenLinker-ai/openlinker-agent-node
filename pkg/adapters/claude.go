package adapters

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/claudepolicy"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerstream"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type ClaudeProvider struct{ Config ProviderConfig }

var (
	claudeStartupOutputDeadline = 2 * time.Minute
	claudeTerminalErrorGrace    = 5 * time.Second
)

type claudeResponse struct {
	Type      string   `json:"type"`
	Subtype   string   `json:"subtype"`
	IsError   bool     `json:"is_error"`
	Result    string   `json:"result"`
	Errors    []string `json:"errors"`
	SessionID string   `json:"session_id"`
}

func (provider ClaudeProvider) Run(ctx context.Context, run RunContext) (resultValue openlinker.RuntimeResult, resultErr error) {
	if run.Emit != nil {
		_ = run.Emit("run.message.delta", map[string]any{"text": "Claude Code is processing the task."})
	}
	config := provider.Config
	if config.SessionIsolation.Enabled() {
		config.Provider = "claude"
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
		bin = "claude"
	}
	workspace := strings.TrimSpace(config.Workspace)
	if workspace == "" {
		workspace, _ = os.Getwd()
	}
	var packageErr error
	run, packageErr = loadSkillPackages(ctx, run, "claude", workspace, config)
	if packageErr != nil {
		return openlinker.RuntimeResult{}, packageErr
	}
	permission := strings.TrimSpace(config.Permission)
	if permission == "" {
		permission = "dontAsk"
	}
	timeout := config.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout-waited)
	defer cancel()
	releaseAuth, authErr := acquireHostAuthPermit(requestCtx, config, run.Emit)
	if authErr != nil {
		return openlinker.RuntimeResult{}, authErr
	}
	defer func() { resultErr = errors.Join(resultErr, releaseAuth()) }()
	var guardErr error
	requestCtx, config, guardErr = guardSession(requestCtx, config)
	if guardErr != nil {
		return resourceOutcome(guardErr, guardErr)
	}
	defer func() { resultValue, resultErr = settleSession(requestCtx, config, resultValue, resultErr) }()
	report, allReported := reportInBackground(requestCtx, run.Emit)
	defer allReported()

	sessionNamespace, sessionKey := providerSessionScope("claude", config, run)
	sessions := storedSessions(config, "claude", workspace)
	var remembered providersession.Record
	clientMode := providerSessionClientMode(config) + skillPackageSessionMode(run)
	if config.SessionReuse && sessionKey != "" {
		if config.sandbox == nil {
			unlock, err := lockSession(requestCtx, sessionNamespace, workspace, sessionKey)
			if err != nil {
				return openlinker.RuntimeResult{}, claudeCanceledResult(err, timeout)
			}
			defer unlock()
		}
		var err error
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
	var response claudeResponse
	var successfulResumeSessionID string
	for attempt := 0; attempt < 2; attempt++ {
		args := claudeArguments(config, permission, remembered.SessionID)
		if config.Original != nil {
			if err := config.Original.Verify(); err != nil {
				return openlinker.RuntimeResult{}, err
			}
			args = append(args, config.Original.Claude()...)
		}
		attemptCtx, stopAttempt := context.WithCancel(requestCtx)
		var command *exec.Cmd
		if config.sandbox != nil {
			command = nativeHostCommand(attemptCtx, config, bin, args)
		} else {
			command = exec.CommandContext(attemptCtx, bin, args...) // #nosec G204 -- operator-configured binary, no shell.
			configureProviderProcess(command)
		}
		command.Dir = workspace
		environment := config.Env
		if environment == nil {
			environment = os.Environ()
		}
		allowlist := append([]string{"ANTHROPIC_API_KEY", "CLAUDE_CONFIG_DIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE"}, config.EnvAllowlist...)
		if config.sandbox == nil {
			command.Env = append(sanitizedEnvironment(environment, allowlist), "LC_ALL=C", "LANG=C")
			if config.ClaudeBaseURL != "" {
				command.Env = append(command.Env, "ANTHROPIC_BASE_URL="+config.ClaudeBaseURL)
			}
		}
		command.Stdin = strings.NewReader(
			buildPrompt(
				"Claude Code",
				runWithSessionHistory(run, remembered),
			),
		)
		observer := providerstream.NewClaudeObserver(report, nil)
		stdout := newClaudeResultStream(stopAttempt, observer)
		stderr := &outputTail{}
		command.Stdout, command.Stderr = stdout, stderr
		stdout.watchStartup(claudeStartupOutputDeadline)
		err, cleanupErr := runClient(command, config)
		stdout.stop()
		stopAttempt()
		if cleanupErr != nil {
			return openlinker.RuntimeResult{}, errors.Join(requestCtx.Err(), cleanupErr)
		}
		var parseErr error
		response, parseErr = stdout.Result()
		if parseErr != nil && stdout.err != nil && requestCtx.Err() == nil {
			return failedResult(codeProtocol, parseErr.Error()+"; check the Claude Code CLI on the Node host."), nil
		}
		if stdout.authFailure != "" && ctx.Err() == nil {
			return claudeAuthFailedResult(config.withoutPrivateText(stdout.authFailure)), nil
		}
		if stdout.silentStartup() && requestCtx.Err() == nil {
			if claudeAuthFailureText(stderr.String()) {
				return claudeAuthFailedResult(config.withoutPrivateText(stderr.WholeLines())), nil
			}
			return failedResult(codeUnresponsive, fmt.Sprintf("Claude Code produced no output within %s; check the Claude CLI login and network on the Node host.", claudeStartupOutputDeadline)), nil
		}
		stoppedAfterFailure := stdout.found && response.failureMessage() != "" && requestCtx.Err() == nil
		if ctxErr := requestCtx.Err(); ctxErr != nil && !stoppedAfterFailure {
			return openlinker.RuntimeResult{}, claudeCanceledResult(ctxErr, timeout)
		}
		if err == nil {
			err = parseErr
			if response.IsError || strings.HasPrefix(response.Subtype, "error") {
				err = errors.New("Claude returned an unsuccessful result")
			}
		}
		if err != nil {
			if remembered.SessionID != "" && attempt == 0 && missingProviderSession(response.failureMessage()+"\n"+stderr.String()) {
				if deleteErr := deleteSessionID(sessions, sessionNamespace, workspace, sessionKey); deleteErr != nil {
					return openlinker.RuntimeResult{}, fmt.Errorf("Claude session recovery failed: %w", deleteErr)
				}
				remembered.SessionID = ""
				recovered = true
				continue
			}
			loginRefused := claudeAuthFailureText(response.failureMessage() + "\n" + stderr.String())
			diagnostic := config.withoutPrivateText(strings.TrimSpace(strings.TrimSpace(response.failureMessage()) + "\n" + strings.TrimSpace(stderr.WholeLines())))
			if loginRefused {
				return claudeAuthFailedResult(diagnostic), nil
			}
			if failure, known := claudeFailedResult(stdout.report.kind, config.withoutPrivateText(stdout.report.text)); known {
				return failure, nil
			}
			return openlinker.RuntimeResult{}, fmt.Errorf("Claude failed: %w: %s", err, boundedText(diagnostic, 500, "no diagnostic output"))
		}
		// Bind evidence to this successful invocation, never a failed resume
		// discarded by the missing-session retry or the subsequently saved map.
		successfulResumeSessionID = remembered.SessionID
		break
	}
	summary := strings.TrimSpace(response.Result)
	if summary == "" {
		return failedResult(codeIncomplete, emptyAnswerText("Claude Code")), nil
	}
	if config.SessionReuse && sessionKey != "" && strings.TrimSpace(response.SessionID) != "" {
		if err := saveSessionForClientMode(
			sessions,
			sessionNamespace,
			workspace,
			sessionKey,
			response.SessionID,
			clientMode,
			remembered.ClientModeGeneration,
			run,
		); err != nil {
			return openlinker.RuntimeResult{}, sessionPersistenceError("Claude", err)
		}
	}
	result := map[string]any{
		"handled_by": "claude", "claude_permission": permission,
		"claude_model": modelLabel(config.Model), "summary": summary,
	}
	if successfulResumeSessionID != "" {
		result["claude_resume_session_id_sha256"] = fmt.Sprintf("%x", sha256.Sum256([]byte(successfulResumeSessionID)))
	}
	if response.SessionID != "" {
		result["claude_session_id_sha256"] = fmt.Sprintf("%x", sha256.Sum256([]byte(response.SessionID)))
	}
	if config.sandbox != nil {
		result["session_isolation"] = "native"
	}

	if config.SessionReuse && sessionKey != "" {
		result["claude_session_reuse"] = true
		result["claude_session_key_hash"] = sessionKeyHash(sessionNamespace, workspace, sessionKey)
		result["claude_session_resumed"] = resumed
		result["claude_session_recovered"] = recovered
	}
	return openlinker.RuntimeResult{
		Status: "success", Output: result,
		Events: []openlinker.RuntimeEvent{{EventType: "run.message.delta", Payload: map[string]any{"text": summary}}},
	}, nil
}

func claudeCanceledResult(cause error, timeout time.Duration) error {
	if errors.Is(cause, context.DeadlineExceeded) {
		return fmt.Errorf("Claude timed out after %s", timeout)
	}
	return cause
}

func claudeAuthFailedResult(reported string) openlinker.RuntimeResult {
	message := "Claude Code on this Node host is not signed in or its login has expired; sign in to the Claude CLI on the host again, then retry."
	if reported = strings.TrimSpace(reported); reported != "" {
		message += " Claude reported: " + reported
	}
	return failedResult(codeAuthentication, boundedText(message, 500, "Claude authentication failed"))
}

func claudeArguments(config ProviderConfig, permission, sessionID string) []string {
	args := []string{"--safe-mode", "--no-chrome", "--disable-slash-commands"}
	if config.Original != nil {
		args[0] = "--bare"
	}
	if config.sandbox != nil {
		if len(config.boundMCPTools) > 0 || config.interactions.OffersQuestion() {
			args = claudepolicy.MCPArgs(claudeRunMCPConfig(config), config.toolPolicy.claude, nativeClaudeTools(config))
		} else {
			args = append(args, "--restricted", "--strict-mcp-config", "--mcp-config", claudeRunMCPConfig(config), "--permission-prompts", "none", "--settings", config.toolPolicy.claude, "--tools", strings.Join(nativeClaudeTools(config), ","))
		}
		permission = "default"
	} else if (len(config.boundMCPTools) > 0 || config.interactions.OffersQuestion()) && len(config.DelegationTargets) == 0 {
		args = claudepolicy.MCPArgs(claudeRunMCPConfig(config), "", claudepolicy.BuiltinTools(config.AllowedTools, config.WebSearch))
	} else if config.DelegationSocket != "" {
		args = []string{"--bare", "--no-chrome", "--disable-slash-commands", "--strict-mcp-config", "--mcp-config", claudeRunMCPConfig(config)}
	}
	args = append(args, "-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--permission-mode", permission)
	if config.Model != "" {
		args = append(args, "--model", config.Model)
	}
	allowed := append([]string(nil), config.AllowedTools...)
	if config.sandbox != nil {
		// A bare Edit/Write allow rule also expands the OS sandbox's writable
		// roots. Grant file mutations only inside this conversation workspace.
		path := "/" + strings.TrimSuffix(config.Workspace, "/") + "/**"
		allowed = []string{"Bash", "Edit(" + path + ")", "Write(" + path + ")"}
		if config.WebSearch {
			allowed = append(allowed, "WebSearch")
		}
	}
	if config.WebSearch && config.sandbox == nil {
		// dontAsk refuses every tool that is not allowed, so lifting the deny alone
		// would leave search unusable. Enabling search grants exactly these two.
		for _, tool := range []string{"WebSearch", "WebFetch"} {
			allowed = appendUniqueString(allowed, tool)
		}
	}
	if config.DelegationSocket != "" {
		for _, tool := range config.interactions.ProviderToolNames(config.DelegationTargets, config.boundMCPTools, config.DelegationBatch) {
			allowed = appendUniqueString(allowed, "mcp__openlinker_delegation__"+tool)
		}
	}
	if len(allowed) > 0 {
		args = append(args, "--allowedTools", strings.Join(allowed, ","))
	}
	if !config.WebSearch {
		args = append(args, "--disallowedTools", "WebSearch,WebFetch")
	}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	return args
}

func (response claudeResponse) failureMessage() string {
	if !response.IsError && !strings.HasPrefix(response.Subtype, "error") {
		return ""
	}
	return response.Result + "\n" + strings.Join(response.Errors, "\n")
}
