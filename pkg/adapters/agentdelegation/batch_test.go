package agentdelegation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const batchRef = "44444444-4444-4444-8444-444444444444"
const batchArgs = `{"request_key":"approved","min_parallel":2,"max_parallel":2,"join":"all","children":[{"slot":"A","target_ref":"` + targetID + `","input":{"message":" first\n题 "}},{"slot":"b_2","target_ref":"` + childID + `","input":{"message":"second"}}]}`
const batchGet = `{"batch_ref":"` + batchRef + `","after_seq":1}`
const batchWait = `{"batch_ref":"` + batchRef + `","after_seq":1,"timeout_ms":30000}`

func nextBatchSnapshot() *openlinker.RuntimeDelegatedBatch {
	return &openlinker.RuntimeDelegatedBatch{
		BatchRef: batchRef, Revision: 2, State: "running", Join: "all", NextSeq: 3,
		Slots:  []openlinker.RuntimeDelegatedBatchSlot{{Slot: "A", State: "running", RunID: parentID}, {Slot: "b_2", State: "running", RunID: childID}},
		Events: []openlinker.RuntimeDelegatedBatchEvent{{Seq: 2, Slot: "A", State: "running"}, {Seq: 3, Slot: "b_2", State: "running"}},
	}
}

func nextBatchCallbacks() Callbacks {
	cb := nextCallbacks()
	cb.Batches = Batches{
		Delegate: func(context.Context, openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
			return nextBatchSnapshot(), nil
		},
		Get: func(context.Context, string, int64) (*openlinker.RuntimeDelegatedBatch, error) {
			return nextBatchSnapshot(), nil
		},
		Wait: func(context.Context, string, int64, int64) (*openlinker.RuntimeDelegatedBatch, error) {
			return nextBatchSnapshot(), nil
		},
	}
	return cb
}

func TestNextBatchNegotiation(t *testing.T) {
	regular := nextBroker(t, nextCallbacks())
	fn := func(b *Broker) []string {
		t.Helper()
		var names []string
		for _, item := range b.tools() {
			tool := item.(map[string]any)
			names = append(names, tool["name"].(string))
			if !strings.HasSuffix(tool["name"].(string), "_batch") {
				continue
			}
			schema := tool["inputSchema"].(map[string]any)
			if schema["additionalProperties"] != false {
				t.Error("batch accepts uncontrolled arguments")
			}
			body, _ := json.Marshal(schema)
			if strings.Contains(string(body), "attempt") || strings.Contains(string(body), "token") {
				t.Error("trusted authority in schema")
			}
		}
		return names
	}
	if !slices.Equal(fn(regular), ToolNames) {
		t.Fatal("legacy tool set changed")
	}
	if _, err := regular.callTool("delegate_batch", []byte(batchArgs)); err == nil {
		t.Fatal("unnegotiated tool")
	}
	b := nextBroker(t, nextBatchCallbacks())
	want := append(slices.Clone(ToolNames), "delegate_batch", "get_delegated_batch", "wait_delegated_batch")
	if !slices.Equal(fn(b), want) {
		t.Fatalf("tool set %v", fn(b))
	}
	for i := range 4 {
		cb := nextBatchCallbacks()
		targets := []string{targetID, childID}
		switch i {
		case 0:
			cb.Batches.Get = nil
		case 1:
			cb.Batches.Wait = nil
		case 2:
			cb.Batches.Delegate = nil
		case 3:
			targets = targets[:1]
		}
		if bad, err := Start(t.Context(), "", parentID, targets, cb); err == nil {
			bad.Close()
			t.Errorf("advertised incomplete batch capability %d", i)
		}
	}
}

func TestNextBatchStrictRequest(t *testing.T) {
	cb := nextBatchCallbacks()
	var calls atomic.Int32
	cb.Batches.Delegate = func(ctx context.Context, r openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
		calls.Add(1)
		if r.RequestKey != "approved" || r.MinParallel != 2 || r.MaxParallel != 2 || r.Join != "all" || len(r.Children) != 2 || r.Children[0].TargetRef != targetID || r.Children[1].TargetRef != childID || r.Children[0].Input["message"] != " first\n题 " {
			t.Error("changed approval")
		}
		return nextBatchSnapshot(), nil
	}
	b := nextBroker(t, cb)
	change := func(before, after string) string { return strings.Replace(batchArgs, before, after, 1) }
	for i, raw := range []string{
		"{}", batchArgs + " {}", change(`"join":"all"`, `"join":"any"`), change("approved", " approved"), change("approved", strings.Repeat("z", 129)),
		change(`"min_parallel":2`, `"min_parallel":0`), change(`"max_parallel":2`, `"max_parallel":1`), change(`"max_parallel":2`, `"max_parallel":3`),
		change(childID, parentID), change(childID, targetID), change("b_2", "A"), change("b_2", "."), change("b_2", strings.Repeat("z", 33)),
		change(`"children"`, `"actor":"p","children"`), change(`"slot":"A"`, `"cost_cap":1,"slot":"A"`), change(`"input":{`, `"input":{"actor_id":1,`),
		change("second", ""), change("second", " "), change("second", strings.Repeat("界", 4001)), change("second", `\ud800`),
		change(`"join"`, `"join":"any","join"`), change(`"slot":"A"`, `"slot":"fake","slot":"A"`), change(`"message":"second"`, `"message":"bad","message":"second"`),
		change(`"min_parallel"`, `"MIN_PARALLEL"`), change(`"slot":"A"`, `"SLOT":"A"`), change(`"input":{`, `"input":null,"input":{`),
	} {
		if _, err := b.callTool("delegate_batch", []byte(raw)); err == nil {
			t.Errorf("accepted invalid shape %d", i)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid inputs reached authority %d times", calls.Load())
	}
	if _, err := b.callTool("delegate_batch", []byte(batchArgs)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{change("second", "third"), change("approved", "new"), change(`"min_parallel":2`, `"min_parallel":1`), change("b_2", "C")} {
		if _, err := b.callTool("delegate_batch", []byte(raw)); err == nil {
			t.Error("conflicting approval accepted")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("opened another group %d", calls.Load())
	}
	if _, err := b.call("delegate_agent", delegationArgs("approved")); err == nil {
		t.Fatal("single used a reserved batch key")
	}
	for _, raw := range []string{`{}`, `{"batch_ref":"` + batchRef + `"}`, strings.Replace(batchGet, "1}", "-1}", 1), strings.Replace(batchGet, "1}", "null}", 1), strings.Replace(batchGet, batchRef, targetID, 1), batchWait, strings.Replace(batchGet, `"after_seq"`, `"after_seq":2,"after_seq"`, 1)} {
		if _, err := b.callTool("get_delegated_batch", []byte(raw)); err == nil {
			t.Error("accepted malformed get")
		}
	}
	for _, raw := range []string{batchGet, strings.Replace(batchWait, "30000", "-1", 1), strings.Replace(batchWait, "30000", "30001", 1), strings.Replace(batchWait, "30000", "null", 1)} {
		if _, err := b.callTool("wait_delegated_batch", []byte(raw)); err == nil {
			t.Error("accepted malformed wait")
		}
	}
	if err := b.EnsureComplete(); err != nil {
		t.Fatalf("Core owns join_pending, got %v", err)
	}
}

func TestNextBatchRevalidateAndAdvance(t *testing.T) {
	cb := nextBatchCallbacks()
	var creates, reads int
	revoked := false
	cb.Batches.Delegate = func(ctx context.Context, request openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
		if revoked {
			return nil, errors.New("private rejected request")
		}
		creates++
		if request.Children[1].Input["message"] != "second" {
			t.Fatal("replayed mutated approved input")
		}
		request.Children[1].Input["message"] = "changed by callback"
		snapshot := nextBatchSnapshot()
		if creates < 3 {
			snapshot.State = "reserved"
			snapshot.Slots[1].State = "reserved"
			snapshot.Slots[1].RunID = ""
		}
		return snapshot, nil
	}
	cb.Batches.Get = func(_ context.Context, ref string, after int64) (*openlinker.RuntimeDelegatedBatch, error) {
		reads++
		if revoked {
			return nil, errors.New("private rejected read")
		}
		if ref != batchRef || after != 1 {
			t.Fatal("cursor changed")
		}
		s := nextBatchSnapshot()
		if creates < 3 {
			s.State = "reserved"
			s.Slots[1].State = "reserved"
			s.Slots[1].RunID = ""
		}
		return s, nil
	}
	b := nextBroker(t, cb)
	if _, err := b.callTool("delegate_batch", []byte(batchArgs)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := b.callTool("get_delegated_batch", []byte(batchGet)); err != nil {
			t.Fatal(err)
		}
	}
	if reads != 3 || creates != 3 {
		t.Fatalf("reads=%d creates=%d", reads, creates)
	}
	revoked = true
	for _, op := range []struct{ name, raw string }{{"delegate_batch", batchArgs}, {"get_delegated_batch", batchGet}} {
		params, _ := json.Marshal(map[string]any{"name": op.name, "arguments": json.RawMessage(op.raw)})
		reply, err := b.dispatch(rpcRequest{JSONRPC: "2.0", Method: "tools/call", Params: params})
		raw, _ := json.Marshal(reply)
		if err != nil || !strings.Contains(string(raw), `"isError":true`) || strings.Contains(string(raw), "private") || strings.Contains(string(raw), batchRef) {
			t.Error("replayed prior result or exposed diagnostics")
		}
	}
}

func TestNextBatchAmbiguityRecovery(t *testing.T) {
	cb := nextBatchCallbacks()
	n := 0
	cb.Batches.Delegate = func(_ context.Context, r openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
		n++
		if n == 1 {
			return nil, context.DeadlineExceeded
		}
		if r.RequestKey != "approved" {
			t.Fatal("retried with another key")
		}
		return nextBatchSnapshot(), nil
	}
	b := nextBroker(t, cb)
	if _, err := b.callTool("delegate_batch", []byte(batchArgs)); err == nil {
		t.Fatal("unknown result returned as success")
	}
	if _, err := b.callTool("delegate_batch", []byte(strings.Replace(batchArgs, "approved", "other", 1))); err == nil {
		t.Fatal("unknown outcome opened another group")
	}
	if _, err := b.callTool("delegate_batch", []byte(batchArgs)); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatal(n)
	}
}

func TestNextBatchWaitBudgetAndConcurrency(t *testing.T) {
	cb := nextBatchCallbacks()
	var starts atomic.Int32
	var once sync.Once
	waiting, release := make(chan struct{}), make(chan struct{})
	cb.Batches.Wait = func(ctx context.Context, ref string, seq, timeout int64) (*openlinker.RuntimeDelegatedBatch, error) {
		deadline, ok := ctx.Deadline()
		if !ok || timeout < 0 || time.Until(deadline).Milliseconds() <= timeout || ref != batchRef || seq != 1 {
			t.Error("server wait did not reserve transport time")
		}
		if timeout == 0 {
			return nextBatchSnapshot(), nil
		}
		starts.Add(1)
		once.Do(func() { close(waiting) })
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nextBatchSnapshot(), nil
	}
	b := nextBroker(t, cb)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	if _, err := b.callTool("delegate_batch", []byte(batchArgs)); err != nil {
		t.Fatal(err)
	}
	c := nextSocket(t, b)
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	d := json.NewDecoder(c)
	nextSend(t, c, 1, "wait_delegated_batch", json.RawMessage(batchWait))
	nextBarrier(t, waiting)
	nextSend(t, c, 2, "get_delegated_batch", json.RawMessage(batchGet))
	nextSend(t, c, 3, "get_delegated_run", map[string]any{"child_run_id": childID})
	var ids []int
	for range 2 {
		var v struct {
			ID     int
			Result json.RawMessage
		}
		if err := d.Decode(&v); err != nil || strings.Contains(string(v.Result), "isError") {
			t.Fatalf("independent query failed: %v", err)
		}
		ids = append(ids, v.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []int{2, 3}) {
		t.Fatal(ids)
	}
	zero := strings.Replace(batchWait, "30000", "0", 1)
	if _, err := b.callTool("wait_delegated_batch", []byte(zero)); err != nil {
		t.Fatal(err)
	}
	close(release)
	var v struct {
		ID     int
		Result json.RawMessage
	}
	if err := d.Decode(&v); err != nil || v.ID != 1 || !strings.Contains(string(v.Result), batchRef) || starts.Load() != 1 {
		t.Fatalf("wait lost: %v", err)
	}
}

func TestNextBatchKeyBudget(t *testing.T) {
	for _, used := range []int{61, 62, 64} {
		t.Run(fmt.Sprint(used), func(t *testing.T) {
			cb := nextBatchCallbacks()
			var n int
			cb.Batches.Delegate = func(context.Context, openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
				n++
				return nextBatchSnapshot(), nil
			}
			b := nextBroker(t, cb)
			for i := range used {
				b.requests[fmt.Sprint(i)] = delegationRequest{Terminal: true}
			}
			_, err := b.callTool("delegate_batch", []byte(batchArgs))
			if (err == nil) != (used == 61) || n != map[bool]int{true: 1, false: 0}[used == 61] {
				t.Errorf("wrong admission at %d", used)
			}
			if used == 61 {
				if _, err := b.call("delegate_agent", delegationArgs("next")); err == nil {
					t.Error("ignored reserved slot keys")
				}
			}
			if used == 62 {
				if _, err := b.call("delegate_agent", delegationArgs("next")); err != nil {
					t.Error("failed batch consumed ordinary keys")
				}
			}
		})
	}
}

func TestNextBatchReplayCollapsesConcurrentStarts(t *testing.T) {
	cb := nextBatchCallbacks()
	var creates, reads atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	cb.Batches.Delegate = func(_ context.Context, r openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
		if creates.Add(1) == 1 {
			close(started)
		}
		<-release
		return nextBatchSnapshot(), nil
	}
	cb.Batches.Get = func(context.Context, string, int64) (*openlinker.RuntimeDelegatedBatch, error) {
		reads.Add(1)
		return nextBatchSnapshot(), nil
	}
	b := nextBroker(t, cb)
	finished := make(chan error, 32)
	for range 32 {
		go func() { _, err := b.callTool("delegate_batch", []byte(batchArgs)); finished <- err }()
	}
	nextBarrier(t, started)
	close(release)
	for range 32 {
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}
	if creates.Load() != 1 || reads.Load() != 31 {
		t.Fatalf("creates=%d current checks=%d", creates.Load(), reads.Load())
	}
}

func TestNextBatchWaitCancellationAndChangedIdentity(t *testing.T) {
	for _, mode := range []string{"canceled", "wrong-group", "wrong-slot", "blocked-tool"} {
		t.Run(mode, func(t *testing.T) {
			cb := nextBatchCallbacks()
			cb.Batches.Get = func(context.Context, string, int64) (*openlinker.RuntimeDelegatedBatch, error) {
				v := nextBatchSnapshot()
				switch mode {
				case "wrong-group":
					v.BatchRef = targetID
				case "wrong-slot":
					v.Slots[1].Slot = "extra"
				}
				return v, nil
			}
			b := nextBroker(t, cb)
			if mode == "blocked-tool" {
				b.boundTools = []BoundTool{boundToolFixture()}
				if _, err := b.callTool("delegate_batch", []byte(batchArgs)); err == nil {
					t.Fatal("bound target escaped through batch")
				}
				return
			}
			if _, err := b.callTool("delegate_batch", []byte(batchArgs)); err != nil {
				t.Fatal(err)
			}
			if mode == "canceled" {
				b.cancel()
			}
			if v, err := b.callTool("get_delegated_batch", []byte(batchGet)); err == nil || v != nil {
				t.Fatal("forwarded unauthorized snapshot")
			}
		})
	}
}
