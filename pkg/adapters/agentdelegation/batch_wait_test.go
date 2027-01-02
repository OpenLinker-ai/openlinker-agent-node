package agentdelegation

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestNextBatchWaitAdvancesWithOriginalInputs(t *testing.T) {
	for _, scenario := range []string{"initial", "tail", "revoked", "revoked_after_create", "unchanged"} {
		t.Run(scenario, func(t *testing.T) {
			cb := nextBatchCallbacks()
			var created, checks, waits int
			var original string
			ready := false
			snapshot := func(state string, rev int64) *openlinker.RuntimeDelegatedBatch {
				result := nextBatchSnapshot()
				result.Revision = rev
				result.NextSeq = rev
				result.Events = nil
				for j := range result.Slots {
					if state == "running" {
						continue
					}
					if scenario == "tail" && j == 0 {
						result.Slots[j].State = "succeeded"
						continue
					}
					result.Slots[j].State = state
					result.Slots[j].RunID = ""
				}
				if state == "reserved" && scenario != "tail" {
					result.State = "reserved"
				}
				return result
			}
			cb.Batches.Delegate = func(ctx context.Context, req openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
				data, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				if original == "" {
					original = string(data)
				}
				if string(data) != original || req.RequestKey != "approved" {
					t.Fatal("changed key or input")
				}
				req.Children[1].Input["message"] = "mutated"
				if !ready {
					return snapshot("reserved", 1), nil
				}
				if scenario == "revoked" {
					return nil, errors.New("access lost")
				}
				created++
				return snapshot("running", 3), nil
			}
			cb.Batches.Wait = func(ctx context.Context, ref string, seq, timeout int64) (*openlinker.RuntimeDelegatedBatch, error) {
				waits++
				if ref != batchRef || seq != 1 || timeout <= 0 {
					t.Fatal("lost wait bounds")
				}
				if scenario == "unchanged" {
					return snapshot("reserved", 1), nil
				}
				ready = true
				return snapshot("admitted", 2), nil
			}
			cb.Batches.Get = func(ctx context.Context, ref string, seq int64) (*openlinker.RuntimeDelegatedBatch, error) {
				checks++
				if ref != batchRef || seq != 1 || created != 1 {
					t.Fatal("wrong verification cursor or order")
				}
				if scenario == "revoked_after_create" {
					return nil, errors.New("access lost")
				}
				return snapshot("running", 3), nil
			}
			b := nextBroker(t, cb)
			if _, err := b.callTool("delegate_batch", []byte(batchArgs)); err != nil {
				t.Fatal(err)
			}
			value, err := b.callTool("wait_delegated_batch", []byte(batchWait))
			if waits != 1 {
				t.Fatalf("wait count %d", waits)
			}
			if scenario == "revoked" || scenario == "revoked_after_create" {
				if err == nil || value != nil {
					t.Fatal("returned stale grant after refusal")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "unchanged" {
				if created != 0 || checks != 0 {
					t.Fatal("resubmitted without admission")
				}
				return
			}
			result := value.(*openlinker.RuntimeDelegatedBatch)
			if created != 1 || checks != 1 || result.Revision != 3 || result.Slots[1].RunID != childID {
				t.Fatalf("wait returned before real advancement: creates=%d reads=%d revision=%d", created, checks, result.Revision)
			}
		})
	}
}
