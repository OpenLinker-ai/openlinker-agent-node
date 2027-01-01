package adapters

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpturn"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func (agent *preparedAgent) failure(ctx context.Context, timeout time.Duration, err error) (openlinker.RuntimeResult, error) {
	name := agent.config.ACPAgent.Name
	if IsCleanupFailure(err) {
		return openlinker.RuntimeResult{}, fmt.Errorf("%s: %w", name, err)
	}
	if cause := ctx.Err(); cause != nil {
		if errors.Is(cause, context.DeadlineExceeded) {
			return openlinker.RuntimeResult{}, fmt.Errorf("%s timed out after %s", name, timeout)
		}
		return openlinker.RuntimeResult{}, cause
	}
	var failure *acpturn.Failure
	if !errors.As(err, &failure) {
		return openlinker.RuntimeResult{}, fmt.Errorf("%s failed: %s", name, agent.clean(err.Error()))
	}
	code, message := agent.modelFailure(failure)
	if code == "" {
		code, message = agent.ownFailure(failure)
	}
	if code == "" {
		return openlinker.RuntimeResult{}, fmt.Errorf("%s failed: %s", name, agent.clean(failure.Error()))
	}
	return failedResult(code, boundedText(agent.clean(message), 500, name+" failed.")), nil
}

func (agent *preparedAgent) modelFailure(failure *acpturn.Failure) (code, message string) {
	if agent.gateway == nil || failure.Kind == acpturn.Unresponsive || failure.Kind == acpturn.Protocol {
		return "", ""
	}
	name, outcome := agent.config.ACPAgent.Name, agent.gateway.Outcome()
	if outcome.LimitReached {
		return codeResourceLimit, fmt.Sprintf("The task was stopped because it reached the limit of %d model requests set by this Agent.", agent.config.ACPMaxModelRequests)
	}
	if failure.Kind == acpturn.Incomplete && failure.Reason != acpturn.ReasonEmptyAnswer {
		return "", ""
	}
	switch {
	case outcome.KeyRefused:
		return codeAuthentication, "The model service refused the key configured for " + name + " on this Node host; replace the key, then retry."
	case outcome.UsageLimited:
		return codeUsageLimit, "The model service of " + name + " reported that a rate or usage limit was reached; retry later."
	case outcome.Unreachable:
		return codeUnreachable, unreachableText(name)
	case outcome.Blocked != "":
		return codeProtocol, name + " asked its model service for " + outcome.Blocked + ", which its agent definition on this Node host does not allow."
	}
	return "", ""
}

func (agent *preparedAgent) ownFailure(failure *acpturn.Failure) (code, message string) {
	name := agent.config.ACPAgent.Name
	reported := func(text string) string {
		if failure.Detail == "" {
			return text
		}
		return text + " " + name + " reported: " + failure.Detail
	}
	switch failure.Kind {
	case acpturn.Authentication:
		return codeAuthentication, reported(name + " on this Node host " + signInAdvice(failure.Reason, agent.config.sandbox != nil))
	case acpturn.UsageLimited:
		return codeUsageLimit, reported(usageLimitText(name))
	case acpturn.Unavailable:
		if agent.gateway == nil {
			return codeUnreachable, reported(unreachableText(name))
		}
	case acpturn.Unresponsive:
		return codeUnresponsive, name + " did not respond: " + failure.Detail + "."
	case acpturn.Protocol:
		return codeProtocol, name + " broke the Agent Client Protocol: " + failure.Detail + "."
	case acpturn.Incomplete:
		return codeIncomplete, incompleteText(name, failure.Reason)
	}
	return "", ""
}

func signInAdvice(reason string, isolated bool) string {
	remedy := "sign in to it on the host again or replace its key"
	if isolated {
		remedy = "check its agent definition"
	}
	if reason == acpturn.ReasonServiceFailed {
		return "could not sign in: its service reported an error and may be temporarily unavailable. Retry later; if it still fails, " + remedy + "."
	}
	refused := "is not signed in, or its login or key was refused; "
	if isolated {
		return refused + "it did not accept the model access prepared by Agent Node; " + remedy + "."
	}
	return refused + remedy + ", then retry."
}

func incompleteText(name, reason string) string {
	switch reason {
	case acpturn.ReasonEmptyAnswer:
		return emptyAnswerText(name)
	case acpturn.ReasonOutputLimit:
		return outputLimitText(name)
	case acpturn.ReasonStepLimit:
		return name + " stopped because the task needed more steps than it allows in one turn; send another message to continue."
	case acpturn.ReasonRefusal:
		return name + " declined to continue with this task."
	}
	return name + " stopped working on this task by itself."
}

func canContinueLater(err error) bool {
	var failure *acpturn.Failure
	return errors.As(err, &failure) && failure.Kind == acpturn.Incomplete && (failure.Reason == acpturn.ReasonOutputLimit || failure.Reason == acpturn.ReasonStepLimit)
}

func (agent *preparedAgent) clean(text string) string {
	private := agent.config.privateText()
	if agent.gateway != nil {
		private.hide(keyLabel, agent.gateway.Token())
		private.hideAddresses(agent.gateway.URL())
	}
	private.hidePlaces(homeLabel, environmentValue(agent.environment, "HOME"))
	return private.clean(text)
}
