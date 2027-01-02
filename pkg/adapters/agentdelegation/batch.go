package agentdelegation

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/wirejson"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

var batchNames = []string{"delegate_batch", "get_delegated_batch", "wait_delegated_batch"}
var slotPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

const invalidBatch = safeToolError("invalid delegation batch")
const badSnapshot = safeToolError("invalid delegated batch response")

type Batches struct {
	Delegate func(context.Context, openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error)
	Get      func(context.Context, string, int64) (*openlinker.RuntimeDelegatedBatch, error)
	Wait     func(context.Context, string, int64, int64) (*openlinker.RuntimeDelegatedBatch, error)
}

func BatchesForAssignment(run openlinker.RuntimeContext) Batches {
	if !run.CanDelegateBatch() {
		return Batches{}
	}
	return Batches{Delegate: run.DelegateBatch, Get: run.GetDelegatedBatch, Wait: run.WaitDelegatedBatch}
}

func (b Batches) Enabled() bool {
	return b.Delegate != nil && b.Get != nil && b.Wait != nil
}

func (b Batches) Configured() bool {
	return b.Delegate != nil || b.Get != nil || b.Wait != nil
}

func (b Batches) Validate(enabled bool, authority *openlinker.RuntimeAuthorityContext, targets []string) error {
	if b.Configured() && (!enabled || !b.Enabled() || authority == nil || authority.PrincipalScopeID == "" || authority.ExecutionProfile != "standard" || len(targets) < 2 || ValidateTargets(targets) != nil) {
		return openlinker.ErrRuntimeDelegationUnsupported
	}
	return nil
}

type batchRegistration struct {
	key        string
	body       []byte
	slots      []string
	ref        string
	pending    *callFlight
	revision   int64
	allStarted bool
}

func (b *Broker) keysUsedLocked() int {
	n := len(b.requests)
	if b.batch != nil {
		n += 1 + len(b.batch.slots)
	}
	return n
}

func exactObject(raw []byte, keys ...string) bool {
	fields, ok := wirejson.Fields(raw)
	if !ok || len(fields) != len(keys) {
		return false
	}
	for _, key := range keys {
		if fields[key] == nil || bytes.Equal(fields[key], []byte("null")) {
			return false
		}
	}
	return true
}

func (b *Broker) parseBatch(raw []byte) (*batchRegistration, error) {
	var req openlinker.RuntimeDelegateBatchRequest
	if decodeArguments(raw, &req) != nil || !exactObject(raw, "request_key", "min_parallel", "max_parallel", "join", "children") ||
		req.RequestKey == "" || strings.TrimSpace(req.RequestKey) != req.RequestKey || len(req.RequestKey) > 128 || req.Join != "all" ||
		len(req.Children) < 2 || len(req.Children) > 4 || req.MinParallel < 1 || req.MaxParallel < req.MinParallel || req.MaxParallel > len(req.Children) {
		return nil, invalidBatch
	}
	fields, _ := wirejson.Fields(raw)
	var children []json.RawMessage
	if json.Unmarshal(fields["children"], &children) != nil || len(children) != len(req.Children) {
		return nil, invalidBatch
	}
	var targets, slots []string
	for i, child := range req.Children {
		text, ok := child.Input["message"].(string)
		if !exactObject(children[i], "slot", "target_ref", "input") ||
			!slotPattern.MatchString(child.Slot) || slices.Contains(slots, child.Slot) ||
			!slices.Contains(b.targets, child.TargetRef) || slices.Contains(targets, child.TargetRef) ||
			!ok || len(child.Input) != 1 || strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > 4000 {
			return nil, invalidBatch
		}
		for _, tool := range b.boundTools {
			if tool.TargetID == child.TargetRef {
				return nil, invalidBatch
			}
		}
		slots = append(slots, child.Slot)
		targets = append(targets, child.TargetRef)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, invalidBatch
	}
	return &batchRegistration{key: req.RequestKey, body: body, slots: slots}, nil
}

func (b *Broker) callBatch(ctx context.Context, name string, raw []byte) (any, error) {
	if !b.callbacks.Batches.Enabled() {
		return nil, safeToolError("batch delegation unavailable")
	}
	if name == "delegate_batch" {
		req, err := b.parseBatch(raw)
		if err != nil {
			return nil, err
		}
		return b.submitBatch(ctx, req, false)
	}
	var req struct {
		Ref     string `json:"batch_ref"`
		After   int64  `json:"after_seq"`
		Timeout int64  `json:"timeout_ms"`
	}
	keys := []string{"batch_ref", "after_seq"}
	if name == "wait_delegated_batch" {
		keys = append(keys, "timeout_ms")
	}
	if decodeArguments(raw, &req) != nil || !exactObject(raw, keys...) || !uuidPattern.MatchString(req.Ref) || req.After < 0 || req.Timeout < 0 || req.Timeout > 30000 {
		return nil, invalidBatch
	}
	b.calls.Lock()
	group := b.batch
	authorized := group != nil && group.ref == req.Ref
	advance := authorized && !group.allStarted
	b.calls.Unlock()
	if !authorized {
		return nil, invalidBatch
	}
	if advance {
		if _, err := b.submitBatch(ctx, group, true); err != nil {
			return nil, err
		}
	}
	return b.readBatch(ctx, group, req.Ref, req.After, req.Timeout, name == "wait_delegated_batch")
}

func (b *Broker) submitBatch(ctx context.Context, req *batchRegistration, advance bool) (any, error) {
	b.calls.Lock()
	group := b.batch
	fresh := group == nil
	if fresh {
		if _, used := b.requests[req.key]; used || advance || b.keysUsedLocked()+1+len(req.slots) > 64 {
			b.calls.Unlock()
			return nil, invalidBatch
		}
		group = req
		b.batch = group
	} else if !bytes.Equal(group.body, req.body) {
		b.calls.Unlock()
		return nil, safeToolError("batch conflicts with the approved request")
	}
	if flight := group.pending; flight != nil {
		b.calls.Unlock()
		if err := flight.wait(ctx); err != nil {
			return nil, err
		}
		if advance {
			return nil, nil
		}
		b.calls.Lock()
		ref := group.ref
		b.calls.Unlock()
		return b.readBatch(ctx, group, ref, 0, 0, false)
	}
	if group.allStarted {
		ref := group.ref
		b.calls.Unlock()
		if advance {
			return nil, nil
		}
		return b.readBatch(ctx, group, ref, 0, 0, false)
	}
	flight := &callFlight{done: make(chan struct{})}
	group.pending = flight
	b.calls.Unlock()
	var request openlinker.RuntimeDelegateBatchRequest
	var result *openlinker.RuntimeDelegatedBatch
	err := json.Unmarshal(group.body, &request)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		result, err = b.callbacks.Batches.Delegate(ctx, request)
	}
	if err == nil {
		err = b.recordBatch(ctx, group, result)
	}
	b.calls.Lock()
	group.pending = nil
	if err != nil && fresh && definiteRejection(err) != "" {
		b.batch = nil
	}
	flight.err = err
	close(flight.done)
	b.calls.Unlock()
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (b *Broker) readBatch(ctx context.Context, group *batchRegistration, ref string, after, timeout int64, wait bool) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var result *openlinker.RuntimeDelegatedBatch
	var err error
	if wait {
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline) - time.Second
			if remaining <= 0 {
				return nil, context.DeadlineExceeded
			}
			timeout = min(timeout, remaining.Milliseconds())
		}
		result, err = b.callbacks.Batches.Wait(ctx, ref, after, timeout)
	} else {
		result, err = b.callbacks.Batches.Get(ctx, ref, after)
	}
	if err != nil {
		return nil, err
	}
	if err = b.recordBatch(ctx, group, result); err != nil {
		return nil, err
	}
	if wait && timeout > 0 {
		for _, slot := range result.Slots {
			if slot.State != "admitted" || slot.RunID != "" {
				continue
			}
			if _, err := b.submitBatch(ctx, group, true); err != nil {
				return nil, err
			}
			return b.readBatch(ctx, group, ref, after, 0, false)
		}
	}
	return result, nil
}

func (b *Broker) recordBatch(ctx context.Context, group *batchRegistration, result *openlinker.RuntimeDelegatedBatch) error {
	if result == nil || !uuidPattern.MatchString(result.BatchRef) || result.Revision <= 0 || result.Join != "all" || len(result.Slots) != len(group.slots) {
		return badSnapshot
	}
	allStarted := true
	for i, slot := range result.Slots {
		if slot.Slot != group.slots[i] || len(slot.Output) > 0 && (slot.State != "succeeded" || len(slot.Output) != 1 || slot.Output["summary"] == nil) {
			return badSnapshot
		}
		if len(slot.Output) > 0 {
			if _, ok := slot.Output["summary"].(string); !ok {
				return badSnapshot
			}
		}
		if slot.RunID == "" && (slot.State == "reserved" || slot.State == "admitted" || slot.State == "starting") {
			allStarted = false
		}
	}
	for _, event := range result.Events {
		if event.Slot != "" && !slices.Contains(group.slots, event.Slot) {
			return badSnapshot
		}
	}
	b.calls.Lock()
	defer b.calls.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if group != b.batch || group.ref != "" && group.ref != result.BatchRef || result.Revision < group.revision {
		return badSnapshot
	}
	group.ref = result.BatchRef
	group.revision = result.Revision
	group.allStarted = allStarted
	return nil
}

func (b *Broker) batchTools(object func(map[string]any, ...string) map[string]any) []any {
	parallel := map[string]any{"type": "integer", "minimum": 1, "maximum": 4}
	child := object(map[string]any{
		"slot":       map[string]any{"type": "string", "pattern": slotPattern.String()},
		"target_ref": map[string]any{"type": "string", "enum": b.targets},
		"input":      object(map[string]any{"message": map[string]any{"type": "string", "minLength": 1, "maxLength": 4000}}, "message"),
	}, "slot", "target_ref", "input")
	create := object(map[string]any{
		"request_key":  map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
		"min_parallel": parallel, "max_parallel": parallel,
		"join":     map[string]any{"type": "string", "enum": []string{"all"}},
		"children": map[string]any{"type": "array", "minItems": 2, "maxItems": 4, "items": child},
	}, "request_key", "min_parallel", "max_parallel", "join", "children")
	ref := map[string]any{"type": "string", "format": "uuid"}
	cursor := map[string]any{"type": "integer", "minimum": 0}
	get := object(map[string]any{"batch_ref": ref, "after_seq": cursor}, "batch_ref", "after_seq")
	wait := object(map[string]any{"batch_ref": ref, "after_seq": cursor, "timeout_ms": map[string]any{"type": "integer", "minimum": 0, "maximum": 30000}}, "batch_ref", "after_seq", "timeout_ms")
	return []any{
		map[string]any{"name": batchNames[0], "description": "Submit the one approved read-only group. Preserve exact inputs, order and limits. Retry only with the same key and body.", "inputSchema": create},
		map[string]any{"name": batchNames[1], "description": "Read the current group and its authorized updates after a cursor. Use 0 for the initial snapshot.", "inputSchema": get},
		map[string]any{"name": batchNames[2], "description": "Wait up to 30 seconds for the approved group. Repeat with next_seq until every slot has finished.", "inputSchema": wait},
	}
}
