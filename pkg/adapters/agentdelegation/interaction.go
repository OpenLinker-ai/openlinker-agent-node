package agentdelegation

import (
	"context"
	"crypto/sha256"
	"errors"
	"strconv"
	"strings"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const InteractionEnv = "OPENLINKER_AGENT_INTERACTIONS"
const questionTool = "ask_user"

type Interactions struct {
	Policy  openlinker.RuntimeInteractionPolicy
	Request func(context.Context, openlinker.RuntimeInteractionRequest) (openlinker.RuntimeInteractionResult, error)
}

func ForAssignment(run openlinker.RuntimeContext) Interactions {
	p := run.InteractionPolicy()
	if p.Mode != "configured" {
		return Interactions{}
	}
	return Interactions{Policy: p, Request: run.RequestInteraction}
}

func VerifiedProvider(provider, version string) bool {
	return provider == "codex" && version == "0.180.0" || provider == "claude" && version == "2.1.358"
}

func InteractionFeatures(provider, version string) ([]string, error) {
	if !VerifiedProvider(provider, version) {
		return nil, errors.New("interactive tools require a verified provider CLI version")
	}
	return []string{openlinker.RuntimeInteractionFeature, openlinker.RuntimeQuestionFeature, openlinker.RuntimeBoundMCPInteractionFeature}, nil
}

func ConfiguredInteractions(value, provider, version, profile string) ([]string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return nil, errors.New(InteractionEnv + " must be a boolean")
	}
	if !enabled {
		return nil, nil
	}
	if profile != "" && profile != "standard" {
		return nil, errors.New("interactive tools require a standard provider profile")
	}
	return InteractionFeatures(provider, version)
}

func (i Interactions) OffersQuestion() bool {
	return i.Policy.CanWait && i.Policy.Question && i.Request != nil
}

func (i Interactions) Validate(trusted bool) error {
	if i.Policy == (openlinker.RuntimeInteractionPolicy{}) {
		return nil
	}
	if !trusted || i.Policy.Version <= 0 || i.Policy.Mode != "configured" || i.Policy.SandboxTool != "fixed" {
		return openlinker.ErrRuntimeInteractionUnsupported
	}
	switch i.Policy.BoundMCP {
	case "fixed", "deny", "ask":
	default:
		return openlinker.ErrRuntimeInteractionUnsupported
	}
	if i.Policy.CanWait && (i.Policy.Question || i.Policy.BoundMCP == "ask") && i.Request == nil {
		return openlinker.ErrRuntimeInteractionUnsupported
	}
	return nil
}

func (i Interactions) ToolNames(targets []string, bound []BoundTool) []string {
	names := BoundToolNames(targets, bound)
	if i.OffersQuestion() {
		names = append(names, questionTool)
	}
	return names
}

func (i Interactions) ProviderToolNames(targets []string, bound []BoundTool, batch bool) []string {
	names := i.ToolNames(targets, bound)
	if batch && len(targets) >= 2 {
		names = append(names, batchNames...)
	}
	return names
}

func (i Interactions) AllowsWaiting() bool {
	return i.Policy.CanWait && (i.Policy.Question || i.Policy.BoundMCP == "ask")
}

type questionReceipt struct {
	pending *callFlight
	digest  [32]byte
	answer  string
}

func (b *Broker) askUser(raw []byte) (any, error) {
	if !b.callbacks.Interactions.OffersQuestion() {
		return nil, safeToolError("questions unavailable")
	}
	var q struct {
		Key    string `json:"request_key"`
		Prompt string `json:"prompt"`
	}
	if err := decodeArguments(raw, &q); err != nil {
		return nil, err
	}
	if strings.TrimSpace(q.Prompt) == "" || len(q.Prompt) > 8192 || q.Key == "" || strings.TrimSpace(q.Key) != q.Key || len(q.Key) > 128 {
		return nil, safeToolError("a prompt and request_key are required")
	}
	ctx, cancel := context.WithTimeout(b.ctx, 25*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return nil, safeToolError("question no longer active")
	}
	digest := sha256.Sum256([]byte(q.Prompt))
	b.calls.Lock()
	receipt, exists := b.questions[q.Key]
	if exists && receipt.digest != digest {
		b.calls.Unlock()
		return nil, safeToolError("request_key conflicts with a previous question")
	}
	if !exists {
		if len(b.questions) >= 64 {
			b.calls.Unlock()
			return nil, safeToolError("question limit reached")
		}
		receipt.digest = digest
		receipt.pending = &callFlight{done: make(chan struct{})}
		b.questions[q.Key] = receipt
		b.calls.Unlock()
		answer, err := b.callbacks.Interactions.Request(ctx, openlinker.RuntimeInteractionRequest{Kind: "question", Tool: questionTool, Prompt: q.Prompt, Environment: "sandbox"})
		if err == nil && ctx.Err() == nil && answer.Decision == "answer" && strings.TrimSpace(answer.Answer) != "" && len(answer.Answer) <= 8192 {
			receipt.answer = answer.Answer
		}
		b.calls.Lock()
		close(receipt.pending.done)
		receipt.pending = nil
		b.questions[q.Key] = receipt
		b.calls.Unlock()
	} else {
		b.calls.Unlock()
		if receipt.pending != nil {
			if err := receipt.pending.wait(ctx); err != nil {
				return nil, err
			}
			b.calls.Lock()
			receipt = b.questions[q.Key]
			b.calls.Unlock()
		}
	}
	if receipt.answer == "" || ctx.Err() != nil {
		return nil, safeToolError("question was declined or is no longer active")
	}
	return map[string]any{"answer": receipt.answer}, nil
}

func (b *Broker) protectedTarget(id string) bool {
	p := b.callbacks.Interactions.Policy
	if p.BoundMCP != "ask" && p.BoundMCP != "deny" {
		return false
	}
	for _, tool := range b.boundTools {
		if tool.TargetID == id {
			return true
		}
	}
	return false
}

func (i Interactions) approve(ctx context.Context, tool BoundTool, input map[string]any, callKey string) bool {
	switch i.Policy.BoundMCP {
	case "":
		return i.Policy == (openlinker.RuntimeInteractionPolicy{})
	case "fixed":
		return true
	case "ask":
		if !i.Policy.CanWait || i.Request == nil || ctx.Err() != nil {
			return false
		}
		bounded, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		answer, err := i.Request(bounded, openlinker.RuntimeInteractionRequest{Kind: "approval", Tool: tool.Name, Environment: "owner_credentials",
			Arguments: input, BindingID: tool.BindingID, BindingDigest: tool.Digest, TargetAgentID: tool.TargetID, CallKey: callKey})
		return err == nil && bounded.Err() == nil && answer.Decision == "approve" && answer.Answer == ""
	}
	return false
}
