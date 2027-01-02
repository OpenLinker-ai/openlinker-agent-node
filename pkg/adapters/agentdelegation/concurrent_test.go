package agentdelegation

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func nextCallbacks() Callbacks {
	return Callbacks{
		CallAgent: func(context.Context, string, any, openlinker.RuntimeCallOptions) (any, error) {
			return openlinker.RuntimeRunSummary{RunID: childID, Status: openlinker.RuntimeRunRunning}, nil
		},
		ReadRun: func(_ context.Context, id string) (*openlinker.RuntimeDelegatedRun, error) {
			return &openlinker.RuntimeDelegatedRun{RuntimeRunSummary: openlinker.RuntimeRunSummary{RunID: id, Status: openlinker.RuntimeRunSuccess}}, nil
		},
	}
}

func nextBroker(t *testing.T, callbacks Callbacks) *Broker {
	t.Helper()
	b, err := Start(t.Context(), "", parentID, []string{targetID, childID}, callbacks)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func nextSocket(t *testing.T, b *Broker) *net.UnixConn {
	t.Helper()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: b.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func nextSend(t *testing.T, c net.Conn, id int, name string, args any) {
	t.Helper()
	err := json.NewEncoder(c).Encode(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func nextBarrier(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("callback did not start")
	}
}

func TestNextBrokerQueriesDuringWait(t *testing.T) {
	for _, mode := range []string{"same_stream", "second_stream", "during_create", "during_question"} {
		t.Run(mode, func(t *testing.T) {
			wait, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			block := func(ctx context.Context) {
				once.Do(func() { close(wait) })
				select {
				case <-ctx.Done():
				case <-release:
				}
			}
			cb := nextCallbacks()
			if mode == "during_question" {
				cb.Interactions = interactiveCallbacks()
				cb.Interactions.Request = func(ctx context.Context, _ openlinker.RuntimeInteractionRequest) (openlinker.RuntimeInteractionResult, error) {
					block(ctx)
					return openlinker.RuntimeInteractionResult{Decision: "answer", Answer: "ok"}, nil
				}
			}
			cb.CallAgent = func(ctx context.Context, _ string, _ any, _ openlinker.RuntimeCallOptions) (any, error) {
				block(ctx)
				return openlinker.RuntimeRunSummary{RunID: childID, Status: openlinker.RuntimeRunRunning}, nil
			}
			cb.ReadRun = func(ctx context.Context, id string) (*openlinker.RuntimeDelegatedRun, error) {
				if id == childID {
					block(ctx)
				}
				return &openlinker.RuntimeDelegatedRun{RuntimeRunSummary: openlinker.RuntimeRunSummary{RunID: id, Status: openlinker.RuntimeRunSuccess}}, nil
			}
			b := nextBroker(t, cb)
			defer close(release)
			c := nextSocket(t, b)
			switch mode {
			case "during_create":
				nextSend(t, c, 1, "delegate_agent", json.RawMessage(delegationArgs("key")))
			case "during_question":
				nextSend(t, c, 1, "ask_user", map[string]any{"prompt": "hello", "request_key": "ask"})
			default:
				nextSend(t, c, 1, "wait_delegated_run", map[string]any{"child_run_id": childID, "wait_ms": 30000})
			}
			nextBarrier(t, wait)
			if mode != "same_stream" {
				c = nextSocket(t, b)
			}
			_ = c.SetDeadline(time.Now().Add(time.Second))
			nextSend(t, c, 2, "get_delegated_run", map[string]any{"child_run_id": targetID})
			var reply struct {
				ID     int
				Result json.RawMessage
			}
			if err := json.NewDecoder(c).Decode(&reply); err != nil || reply.ID != 2 || !strings.Contains(string(reply.Result), targetID) {
				t.Fatalf("independent query was stalled by %s: %v", mode, err)
			}
		})
	}
}

func TestNextBrokerNoStaleReadAfterRevoke(t *testing.T) {
	var allowed atomic.Bool
	allowed.Store(true)
	cb := nextCallbacks()
	cb.ReadRun = func(_ context.Context, id string) (*openlinker.RuntimeDelegatedRun, error) {
		if !allowed.Load() {
			return nil, errors.New("private authorization failure")
		}
		return &openlinker.RuntimeDelegatedRun{RuntimeRunSummary: openlinker.RuntimeRunSummary{RunID: id, Status: openlinker.RuntimeRunSuccess}}, nil
	}
	b := nextBroker(t, cb)
	if _, err := b.call("delegate_agent", delegationArgs("read")); err != nil {
		t.Fatal(err)
	}
	allowed.Store(false)
	if v, err := b.call("delegate_agent", delegationArgs("read")); err == nil || v != nil {
		t.Fatal("cached result bypassed current read permission")
	}
}

func TestNextBrokerRejectsLateRead(t *testing.T) {
	cb := nextCallbacks()
	started, release := make(chan struct{}), make(chan struct{})
	cb.ReadRun = func(_ context.Context, id string) (*openlinker.RuntimeDelegatedRun, error) {
		close(started)
		<-release
		return &openlinker.RuntimeDelegatedRun{RuntimeRunSummary: openlinker.RuntimeRunSummary{RunID: id, Status: openlinker.RuntimeRunSuccess}, Output: map[string]any{"secret": "stale"}}, nil
	}
	b := nextBroker(t, cb)
	done := make(chan bool, 1)
	go func() {
		v, err := b.call("get_delegated_run", []byte(`{"child_run_id":"`+childID+`"}`))
		done <- v == nil && err != nil
	}()
	nextBarrier(t, started)
	b.cancel()
	close(release)
	if !<-done {
		t.Fatal("forwarded an answer after attempt cancellation")
	}
}

func TestNextBrokerDoesNotDuplicateCreation(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	cb := nextCallbacks()
	cb.CallAgent = func(ctx context.Context, _ string, _ any, _ openlinker.RuntimeCallOptions) (any, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return openlinker.RuntimeRunSummary{RunID: childID, Status: openlinker.RuntimeRunRunning}, nil
	}
	b := nextBroker(t, cb)
	results := make(chan error, 20)
	for range 20 {
		go func() { _, err := b.call("delegate_agent", delegationArgs("same")); results <- err }()
	}
	nextBarrier(t, started)
	conflict := make(chan error, 1)
	go func() {
		_, err := b.call("delegate_agent", []byte(strings.Replace(string(delegationArgs("same")), `"input":{}`, `"input":{"different":true}`, 1)))
		conflict <- err
	}()
	select {
	case err := <-conflict:
		if err == nil {
			t.Error("changed request succeeded")
		}
	case <-time.After(time.Second):
		t.Error("conflict blocked on the creation callback")
	}
	close(release)
	for range 20 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("single requests created %d children", calls.Load())
	}
}
