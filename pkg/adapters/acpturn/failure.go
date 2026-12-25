package acpturn

import (
	"errors"
	"io"
	"strings"
	"unicode"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acprpc"
)

const (
	codeAuthenticationRequired = -32000
	codeUnknownSession         = -32002
	maxDetailLength            = 300
)

type Kind string

const (
	Authentication Kind = "authentication"
	UsageLimited   Kind = "usage_limited"
	Unavailable    Kind = "unavailable"
	Unresponsive   Kind = "unresponsive"
	Protocol       Kind = "protocol"
	Incomplete     Kind = "incomplete"
	Exited         Kind = "exited"
	Rejected       Kind = "rejected"
)

const (
	ReasonEmptyAnswer   = "empty_answer"
	ReasonCancelled     = "cancelled"
	ReasonOutputLimit   = "max_tokens"
	ReasonStepLimit     = "max_turn_requests"
	ReasonRefusal       = "refusal"
	ReasonServiceFailed = "service_failed"
)

var ErrProcessCleanup = errors.New("the agent's processes could not be stopped completely")

type Failure struct {
	Kind   Kind
	Reason string
	Detail string
}

func (failure *Failure) Error() string {
	text := map[Kind]string{
		Authentication: "the agent is not signed in",
		UsageLimited:   "the agent reached its usage limit",
		Unavailable:    "the agent could not complete the request",
		Unresponsive:   "the agent did not respond",
		Protocol:       "the agent broke the Agent Client Protocol",
		Incomplete:     "the agent stopped before finishing",
		Exited:         "the agent ended before it answered",
		Rejected:       "the agent could not complete the request",
	}[failure.Kind]
	if failure.Reason != "" {
		text += " (" + failure.Reason + ")"
	}
	if failure.Detail != "" {
		text += ": " + failure.Detail
	}
	return text
}

func (failure *Failure) declined() bool {
	return failure.Kind == Rejected || failure.Kind == Unavailable
}

func (t *turn) explain(err error) error {
	var rejected *acprpc.Error
	switch {
	case errors.As(err, &rejected):
		return &Failure{Kind: t.rejectionKind(rejected), Detail: firstWords(t.clean(rejected.Message))}
	case errors.Is(err, acprpc.ErrProtocol):
		return &Failure{Kind: Protocol, Detail: strings.TrimPrefix(err.Error(), acprpc.ErrProtocol.Error()+": ")}
	case errors.Is(err, io.EOF), errors.Is(err, acprpc.ErrDisconnected):
		return &Failure{Kind: Exited}
	}
	return err
}

func (t *turn) rejectionKind(rejected *acprpc.Error) Kind {
	if rejected.Code == codeAuthenticationRequired {
		return Authentication
	}
	switch t.config.ModelAccess.Meaning(rejected.Code, rejected.Message) {
	case acpagent.KeyRefused:
		return Authentication
	case acpagent.UsageLimited:
		return UsageLimited
	case acpagent.Unavailable:
		return Unavailable
	}
	return Rejected
}

func (t *turn) clean(text string) string {
	if t.config.Clean == nil {
		return text
	}
	return t.config.Clean(text)
}

func readable(text string) []rune {
	return []rune(strings.Join(strings.FieldsFunc(text, func(char rune) bool {
		return unicode.IsSpace(char) || unicode.IsControl(char) || char == unicode.ReplacementChar
	}), " "))
}

func firstWords(text string) string {
	words := readable(text)
	if len(words) > maxDetailLength {
		return string(words[:maxDetailLength]) + "…"
	}
	return string(words)
}

func lastWords(text string) string {
	words := readable(text)
	if len(words) > maxDetailLength {
		return "…" + string(words[len(words)-maxDetailLength:])
	}
	return string(words)
}
