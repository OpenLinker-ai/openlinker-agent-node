package adapters

import (
	"errors"
	"fmt"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexrpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexturn"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const (
	codeAuthentication = "PROVIDER_AUTH_FAILED"
	codeUsageLimit     = "PROVIDER_USAGE_LIMITED"
	codeUnreachable    = "PROVIDER_UNREACHABLE"
	codeUnresponsive   = "PROVIDER_UNRESPONSIVE"
	codeProtocol       = "PROVIDER_PROTOCOL_ERROR"
	codeIncomplete     = "PROVIDER_INCOMPLETE"
	codeResourceLimit  = "RESOURCE_LIMIT_EXCEEDED"
)

func usageLimitText(name string) string {
	return name + " reached a rate or usage limit; retry later."
}

func unreachableText(name string) string {
	return "The model service of " + name + " could not be reached or was temporarily unavailable; retry later."
}

func emptyAnswerText(name string) string { return name + " finished without an answer." }

func outputLimitText(name string) string {
	return name + " stopped because its answer reached the maximum length."
}

func codexFailure(err error) (openlinker.RuntimeResult, error) {
	failed := fmt.Errorf("Codex failed: %w", err)
	var violation codexrpc.ProtocolError
	switch {
	case IsCleanupFailure(err):
		return openlinker.RuntimeResult{}, failed
	case errors.Is(err, codexturn.ErrAuthentication):
		return failedResult(codeAuthentication, "Codex on this Node host is not signed in, or its login or key was refused; sign in to the Codex CLI on the host again, then retry."), nil
	case errors.Is(err, codexturn.ErrUsageLimit):
		return failedResult(codeUsageLimit, usageLimitText("Codex")), nil
	case errors.Is(err, codexturn.ErrServiceUnavailable):
		return failedResult(codeUnreachable, unreachableText("Codex")), nil
	case errors.Is(err, codexturn.ErrUnresponsive):
		return failedResult(codeUnresponsive, err.Error()+"; check the Codex CLI on the Node host."), nil
	case errors.As(err, &violation):
		return failedResult(codeProtocol, violation.Error()+"; check the Codex CLI on the Node host."), nil
	case errors.Is(err, codexturn.ErrNoAnswer):
		return failedResult(codeIncomplete, emptyAnswerText("Codex")), nil
	case errors.Is(err, codexturn.ErrResponseMessageLimit):
		return failedResult(codeIncomplete, failed.Error()), nil
	}
	return openlinker.RuntimeResult{}, failed
}

func claudeFailedResult(kind, text string) (openlinker.RuntimeResult, bool) {
	reported := func(code, message string) (openlinker.RuntimeResult, bool) {
		if text != "" {
			message += " Claude reported: " + text
		}
		return failedResult(code, boundedText(message, 500, "Claude Code failed.")), true
	}
	switch kind {
	case "authentication_failed", "oauth_org_not_allowed", "account_on_hold":
		return claudeAuthFailedResult(text), true
	case "rate_limit", "billing_error":
		return reported(codeUsageLimit, usageLimitText("Claude Code"))
	case "server_error", "overloaded":
		return reported(codeUnreachable, unreachableText("Claude Code"))
	case "max_output_tokens":
		return failedResult(codeIncomplete, outputLimitText("Claude Code")), true
	}
	return openlinker.RuntimeResult{}, false
}
