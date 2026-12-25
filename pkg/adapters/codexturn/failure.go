package codexturn

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexrpc"
)

var (
	ErrAuthentication     = errors.New("its login or key was refused")
	ErrUsageLimit         = errors.New("a rate or usage limit was reached")
	ErrServiceUnavailable = errors.New("the model service was unavailable")
	ErrNoAnswer           = errors.New("Codex completed without a final message")
	ErrUnresponsive       = errors.New("Codex did not finish starting")

	errFailedTurn = errors.New("Codex reported a failed turn")

	unexpectedStatus = regexp.MustCompile(`^unexpected status ([0-9]{3}) `)
	usageLimitKinds  = []string{
		"usageLimitExceeded", "rateLimitExceeded",
		"apiKeySpendLimitExceeded", "projectSpendLimitExceeded", "organizationSpendLimitExceeded", "gatewaySpendLimitExceeded",
	}
	unavailableKinds = []string{"internalServerError", "serverOverloaded", "flexUnavailable"}
	connectionKinds  = []string{"httpConnectionFailed", "responseStreamConnectionFailed", "responseStreamDisconnected", "responseTooManyFailedAttempts"}
)

func failedTurn(failure *codexrpc.TurnError) error {
	if cause := failureCause(failure); cause != nil {
		return fmt.Errorf("%w: %w", errFailedTurn, cause)
	}
	return errFailedTurn
}

func failureCause(failure *codexrpc.TurnError) error {
	if failure == nil || failure.CodexErrorInfo == nil {
		return nil
	}
	var kind string
	if json.Unmarshal(*failure.CodexErrorInfo, &kind) == nil {
		return namedCause(kind, failure.Message)
	}
	var connection map[string]struct {
		Status *int `json:"httpStatusCode"`
	}
	if json.Unmarshal(*failure.CodexErrorInfo, &connection) != nil || len(connection) != 1 {
		return nil
	}
	for kind, detail := range connection {
		switch {
		case !slices.Contains(connectionKinds, kind):
		case detail.Status == nil:
			return ErrServiceUnavailable
		default:
			return statusCause(*detail.Status)
		}
	}
	return nil
}

func namedCause(kind, message string) error {
	switch {
	case kind == "unauthorized":
		return ErrAuthentication
	case slices.Contains(usageLimitKinds, kind):
		return ErrUsageLimit
	case slices.Contains(unavailableKinds, kind):
		return ErrServiceUnavailable
	case kind == "other":
		if match := unexpectedStatus.FindStringSubmatch(message); match != nil {
			status, _ := strconv.Atoi(match[1])
			return statusCause(status)
		}
	}
	return nil
}

func statusCause(status int) error {
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return ErrAuthentication
	case status == http.StatusTooManyRequests, status == http.StatusPaymentRequired:
		return ErrUsageLimit
	case status >= http.StatusInternalServerError:
		return ErrServiceUnavailable
	}
	return nil
}
