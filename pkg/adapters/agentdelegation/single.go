package agentdelegation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type singleRequest struct {
	Target string         `json:"target_agent_id"`
	Input  map[string]any `json:"input"`
	Reason string         `json:"reason,omitempty"`
	Key    string         `json:"request_key"`
}

func (b *Broker) readSingle(ctx context.Context, id string) (*openlinker.RuntimeDelegatedRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run, err := b.callbacks.ReadRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if run == nil || run.RunID != "" && run.RunID != id {
		return nil, safeToolError("invalid delegated Run result")
	}
	return run, nil
}

func (b *Broker) requireTerminal(ctx context.Context, requests map[string]delegationRequest) error {
	for _, request := range requests {
		if request.Terminal {
			continue
		}
		if request.RunID == "" {
			return safeToolError("delegation creation is unresolved; retry its request_key before finishing")
		}
		run, err := b.readSingle(ctx, request.RunID)
		if err != nil {
			return err
		}
		if !terminalRun(run) {
			return safeToolError("delegated Run is unfinished: " + request.RunID)
		}
		b.markTerminal(request.RunID)
	}
	return ctx.Err()
}

func (b *Broker) createSingle(ctx context.Context, request singleRequest, digest [32]byte, bound *BoundTool) (result any, err error) {
	b.calls.Lock()
	previous, exists := b.requests[request.Key]
	if exists && previous.Digest != digest || b.batch != nil && b.batch.key == request.Key {
		b.calls.Unlock()
		return nil, safeToolError("request_key conflicts with a previous request")
	}
	if previous.Denied {
		b.calls.Unlock()
		return nil, safeToolError("tool call not approved")
	}
	if previous.Pending != nil {
		b.calls.Unlock()
		if err = previous.Pending.wait(ctx); err != nil {
			return nil, err
		}
		return b.createSingle(ctx, request, digest, bound)
	}
	if previous.RunID != "" {
		b.calls.Unlock()
		current, err := b.readSingle(ctx, previous.RunID)
		if err != nil {
			return nil, err
		}
		if terminalRun(current) {
			b.markTerminal(previous.RunID)
		}
		if current.RunID != "" {
			return current.RuntimeRunSummary, nil
		}
		return previous.Summary, nil
	}
	var pending map[string]delegationRequest
	if !exists {
		if b.keysUsedLocked() >= 64 {
			b.calls.Unlock()
			return nil, safeToolError("delegation request limit reached")
		}
		pending = maps.Clone(b.requests)
	}
	flight := &callFlight{done: make(chan struct{})}
	reservation := delegationRequest{Pending: flight, Digest: digest}
	b.requests[request.Key] = reservation
	b.calls.Unlock()
	remove := !exists
	defer func() {
		b.calls.Lock()
		if remove {
			delete(b.requests, request.Key)
		} else {
			reservation.Pending = nil
			b.requests[request.Key] = reservation
		}
		flight.err = err
		close(flight.done)
		b.calls.Unlock()
	}()
	if err = b.requireTerminal(ctx, pending); err != nil {
		return nil, err
	}
	keyDigest := sha256.Sum256([]byte(b.runID + "\x00" + request.Key))
	options := openlinker.RuntimeCallOptions{Reason: request.Reason, IdempotencyKey: "native-delegation-" + hex.EncodeToString(keyDigest[:])}
	if bound != nil {
		if !exists && !b.callbacks.Interactions.approve(ctx, *bound, request.Input, options.IdempotencyKey) {
			remove = false
			reservation.Denied = true
			reservation.Terminal = true
			return nil, safeToolError("tool call not approved")
		}
		options.Metadata = map[string]any{CallMetadataKey: map[string]any{"binding_id": bound.BindingID, "digest": bound.Digest}}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	remove = false
	created, err := b.callbacks.CallAgent(ctx, request.Target, request.Input, options)
	if err != nil {
		if reason := definiteRejection(err); reason != "" && !exists {
			remove = true
			return nil, safeToolError(reason)
		}
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(created)
	if err != nil {
		return nil, err
	}
	var summary openlinker.RuntimeRunSummary
	if json.Unmarshal(raw, &summary) != nil || !uuidPattern.MatchString(summary.RunID) {
		return nil, safeToolError("invalid delegated Run response")
	}
	reservation.RunID = summary.RunID
	reservation.Summary = summary
	return summary, nil
}
