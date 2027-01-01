package codexturn

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexrpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
)

var causes = []error{ErrAuthentication, ErrUsageLimit, ErrServiceUnavailable, ErrNoAnswer, ErrUnresponsive, codexrpc.ErrProtocol, ErrResponseMessageLimit, ErrSessionMissing}

func runScenario(t *testing.T, scenario string, startLimit time.Duration) (string, error) {
	t.Helper()
	directory := t.TempDir()
	program := filepath.Join(directory, "codex")
	providertest.WriteCodexRPCFixture(t, program, scenario)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, answer, err := Run(ctx, Config{Sandbox: "read-only", Prompt: "task", StartLimit: startLimit, Prepare: func(ctx context.Context) (PreparedCommand, error) {
		command := exec.CommandContext(ctx, program)
		providerprocess.Configure(command)
		command.Env = os.Environ()
		return PreparedCommand{Command: command, Workspace: directory}, nil
	}})
	return answer, err
}

func requireOnlyCause(t *testing.T, err, want error) {
	t.Helper()
	for _, cause := range causes {
		if errors.Is(err, cause) != (want != nil && cause == want) {
			t.Errorf("%v: is %q = %t", err, cause, errors.Is(err, cause))
		}
	}
}

func TestFailedTurnsNameTheirCause(t *testing.T) {
	status := func(kind string, code any) any { return map[string]any{kind: map[string]any{"httpStatusCode": code}} }
	const private = " private diagnostic Bearer synthetic-secret, url: https://private.invalid/v1/responses"
	for name, test := range map[string]struct {
		info     any
		message  string
		want     error
		reported bool
	}{
		"plan limit":               {info: "usageLimitExceeded", want: ErrUsageLimit, reported: true},
		"key spending limit":       {info: "apiKeySpendLimitExceeded", want: ErrUsageLimit},
		"project spending limit":   {info: "projectSpendLimitExceeded", want: ErrUsageLimit},
		"company spending limit":   {info: "organizationSpendLimitExceeded", want: ErrUsageLimit},
		"gateway spending limit":   {info: "gatewaySpendLimitExceeded", want: ErrUsageLimit},
		"rate limit":               {info: "rateLimitExceeded", want: ErrUsageLimit},
		"429 after retries":        {info: status("responseTooManyFailedAttempts", 429), want: ErrUsageLimit, reported: true},
		"signed out":               {info: "unauthorized", want: ErrAuthentication},
		"401":                      {info: status("httpConnectionFailed", 401), want: ErrAuthentication},
		"403":                      {info: status("httpConnectionFailed", 403), want: ErrAuthentication},
		"401 from older clients":   {info: "other", message: "unexpected status 401 Unauthorized:", want: ErrAuthentication, reported: true},
		"403 from older clients":   {info: "other", message: "unexpected status 403 Forbidden:", want: ErrAuthentication},
		"402":                      {info: status("httpConnectionFailed", 402), want: ErrUsageLimit},
		"429 from older clients":   {info: "other", message: "unexpected status 429 Too Many Requests:", want: ErrUsageLimit},
		"503 from older clients":   {info: "other", message: "unexpected status 503 Service Unavailable:", want: ErrServiceUnavailable},
		"529 from older clients":   {info: "other", message: "unexpected status 529 <unknown status code>:", want: ErrServiceUnavailable},
		"internal error":           {info: "internalServerError", want: ErrServiceUnavailable},
		"overloaded":               {info: "serverOverloaded", want: ErrServiceUnavailable},
		"500":                      {info: status("httpConnectionFailed", 500), want: ErrServiceUnavailable},
		"503":                      {info: status("httpConnectionFailed", 503), want: ErrServiceUnavailable},
		"no connection":            {info: status("responseStreamConnectionFailed", nil), want: ErrServiceUnavailable, reported: true},
		"lost connection":          {info: status("responseStreamDisconnected", nil), want: ErrServiceUnavailable},
		"rejected input":           {info: "badRequest"},
		"400":                      {info: status("httpConnectionFailed", 400)},
		"400 from older clients":   {info: "other", message: "unexpected status 400 Bad Request:"},
		"policy":                   {info: "cyberPolicy"},
		"unknown kind":             {info: "somethingNew", message: "see unexpected status 401 Unauthorized:"},
		"unknown shape":            {info: map[string]any{"somethingNew": map[string]any{"httpStatusCode": 401}}},
		"status as text":           {info: map[string]any{"httpConnectionFailed": map[string]any{"httpStatusCode": "401"}}},
		"no kind":                  {message: "unexpected status 401 is what the user asked about"},
		"status only in user text": {info: "other", message: "the task says unexpected status 401 Unauthorized:"},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"message": test.message + private, "codexErrorInfo": test.info})
			if err != nil {
				t.Fatal(err)
			}
			var failure codexrpc.TurnError
			if err := json.Unmarshal(raw, &failure); err != nil {
				t.Fatal(err)
			}
			requireFailedTurn(t, failedTurn(&failure), test.want)
			if !test.reported {
				return
			}
			answer, err := runScenario(t, providertest.FailedCodexTurn(test.info, test.message+private), 0)
			if answer != "" {
				t.Errorf("an unfinished answer was returned: %q", answer)
			}
			requireFailedTurn(t, err, test.want)
		})
	}
	t.Run("without details", func(t *testing.T) {
		answer, err := runScenario(t, "failed", 0)
		if answer != "" {
			t.Errorf("an unfinished answer was returned: %q", answer)
		}
		requireFailedTurn(t, err, nil)
	})
}

func requireFailedTurn(t *testing.T, err, want error) {
	t.Helper()
	if err == nil || !strings.HasPrefix(err.Error(), "Codex reported a failed turn") {
		t.Fatalf("error %v", err)
	}
	if want == nil && err.Error() != "Codex reported a failed turn" {
		t.Errorf("an unexplained failure changed its text: %v", err)
	}
	if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "synthetic-secret") {
		t.Errorf("provider text was published: %v", err)
	}
	requireOnlyCause(t, err, want)
}

func TestAnEmptyAnswerIsNamed(t *testing.T) {
	answer, err := runScenario(t, "no-answer", 0)
	if err == nil || answer != "" || err.Error() != "Codex completed without a final message" {
		t.Fatalf("answer %q, error %v", answer, err)
	}
	requireOnlyCause(t, err, ErrNoAnswer)
}

func TestProtocolViolationsAreNamed(t *testing.T) {
	for _, scenario := range []string{"malformed", "overflow", "unknown-status"} {
		t.Run(scenario, func(t *testing.T) {
			answer, err := runScenario(t, scenario, 0)
			if err == nil || answer != "" {
				t.Fatalf("answer %q, error %v", answer, err)
			}
			requireOnlyCause(t, err, codexrpc.ErrProtocol)
		})
	}
}

func TestAClientThatNeverStartsIsStopped(t *testing.T) {
	for scenario, limit := range map[string]time.Duration{"silent": time.Second, "silent-thread": 4 * time.Second} {
		t.Run(scenario, func(t *testing.T) {
			started := time.Now()
			_, err := runScenario(t, scenario, limit)
			if elapsed := time.Since(started); elapsed > 12*time.Second {
				t.Errorf("waited %s", elapsed)
			}
			if err == nil || !strings.Contains(err.Error(), limit.String()) {
				t.Errorf("the limit is not named: %v", err)
			}
			requireOnlyCause(t, err, ErrUnresponsive)
		})
	}
	t.Run("a long turn is not limited", func(t *testing.T) {
		const limit = 3 * time.Second
		answer, err := runScenario(t, "slow-turn", limit)
		if err != nil || answer != "provider answer" {
			t.Fatalf("answer %q, error %v", answer, err)
		}
	})
	t.Run("cancellation is not a start failure", func(t *testing.T) {
		directory := t.TempDir()
		program := filepath.Join(directory, "codex")
		providertest.WriteCodexRPCFixture(t, program, "silent")
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		_, _, err := Run(ctx, Config{Sandbox: "read-only", Prompt: "task", StartLimit: time.Minute, Prepare: func(ctx context.Context) (PreparedCommand, error) {
			command := exec.CommandContext(ctx, program)
			providerprocess.Configure(command)
			command.Env = os.Environ()
			return PreparedCommand{Command: command, Workspace: directory}, nil
		}})
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnresponsive) {
			t.Fatal(err)
		}
	})
}
