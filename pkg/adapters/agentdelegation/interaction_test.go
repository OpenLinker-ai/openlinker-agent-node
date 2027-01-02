package agentdelegation

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func interactiveCallbacks() Interactions {
	return Interactions{Policy: openlinker.RuntimeInteractionPolicy{Mode: "configured", Version: 3, CanWait: true, Question: true, BoundMCP: "ask", SandboxTool: "fixed"}}
}

func TestInteractionBrokerQuestionAndRefusalOverPrivateSocket(t *testing.T) {
	for _, mode := range []string{"answer", "deny", "error", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			callbacks := interactiveCallbacks()
			var calls atomic.Int32
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			callbacks.Request = func(ctx context.Context, r openlinker.RuntimeInteractionRequest) (openlinker.RuntimeInteractionResult, error) {
				calls.Add(1)
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 30*time.Second || r.Kind != "question" || r.Tool != "ask_user" || r.Environment != "sandbox" || r.Prompt != "private question" {
					t.Error("incorrect policy, prompt or time budget")
				}
				switch mode {
				case "deny":
					return openlinker.RuntimeInteractionResult{Decision: "deny"}, nil
				case "error":
					return openlinker.RuntimeInteractionResult{}, errors.New("sensitive error from remote runtime")
				case "cancel":
					cancel()
					return openlinker.RuntimeInteractionResult{Decision: "answer", Answer: "stale answer"}, nil
				default:
					return openlinker.RuntimeInteractionResult{Decision: "answer", Answer: "private reply"}, nil
				}
			}
			broker, err := StartBound(ctx, "", parentID, nil, nil, Callbacks{Interactions: callbacks}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer broker.Close()
			socket, err := net.Dial("unix", broker.Socket)
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			_ = socket.SetDeadline(time.Now().Add(3 * time.Second))
			encoder, decoder := json.NewEncoder(socket), json.NewDecoder(socket)
			call := func(method string, arguments map[string]any) string {
				t.Helper()
				if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": method, "id": 1, "params": map[string]any{"name": "ask_user", "arguments": arguments}}); err != nil {
					t.Fatal(err)
				}
				var reply json.RawMessage
				if err := decoder.Decode(&reply); err != nil && mode != "cancel" {
					t.Fatal(err)
				}
				return string(reply)
			}
			if !strings.Contains(call("tools/list", nil), "ask_user") {
				t.Fatal("question-only tool missing")
			}
			for _, invalid := range []map[string]any{{"prompt": "private question", "request_key": "q", "actor_id": targetID}, {"prompt": "  ", "request_key": "q"}, {"prompt": "question"}} {
				if !strings.Contains(call("tools/call", invalid), `"isError":true`) {
					t.Fatal("accepted invalid provider input")
				}
			}
			args := map[string]any{"prompt": "private question", "request_key": "q"}
			reply := call("tools/call", args)
			if strings.Contains(reply, "stale answer") || strings.Contains(reply, "sensitive error") || strings.Contains(reply, "private question") {
				t.Fatal("unexpected disclosure")
			}
			if mode == "cancel" {
				return
			}
			if (mode == "answer") != strings.Contains(reply, "private reply") {
				t.Fatal("incorrect answer routing")
			}
			if mode != "answer" && !strings.Contains(reply, `"isError":true`) {
				t.Fatal("refusal reported as success")
			}
			if again := call("tools/call", args); again != reply {
				t.Fatal("duplicate request changed result")
			}
			args["prompt"] = "different"
			if !strings.Contains(call("tools/call", args), `"isError":true`) {
				t.Fatal("ambiguous question key accepted")
			}
			if calls.Load() != 1 {
				t.Fatalf("unexpected request count %d", calls.Load())
			}
			if err := broker.EnsureComplete(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInteractionBrokerApprovalGatesActualBoundCall(t *testing.T) {
	for _, mode := range []string{"approve", "deny", "unavailable", "forbidden", "sync", "ambiguous", "missing", "fixed"} {
		t.Run(mode, func(t *testing.T) {
			tool := boundToolFixture()
			policy := interactiveCallbacks()
			policy.Policy.Question = false
			var approval openlinker.RuntimeInteractionRequest
			asks, calls := 0, 0
			policy.Request = func(ctx context.Context, r openlinker.RuntimeInteractionRequest) (openlinker.RuntimeInteractionResult, error) {
				asks++
				approval = r
				if mode == "deny" {
					return openlinker.RuntimeInteractionResult{Decision: "deny"}, nil
				}
				if mode == "unavailable" {
					return openlinker.RuntimeInteractionResult{}, errors.New("private network failure")
				}
				return openlinker.RuntimeInteractionResult{Decision: "approve"}, nil
			}
			if mode == "sync" {
				policy.Policy.CanWait = false
			}
			if mode == "forbidden" {
				policy.Policy.BoundMCP = "deny"
			}
			if mode == "missing" {
				policy.Request = nil
			}
			if mode == "fixed" {
				policy = Interactions{}
			}
			b, err := StartBound(context.Background(), "", parentID, []string{targetID}, []BoundTool{tool}, Callbacks{
				Interactions: policy,
				CallAgent: func(ctx context.Context, target string, input any, opts openlinker.RuntimeCallOptions) (any, error) {
					calls++
					if mode != "fixed" && (approval.Kind != "approval" || approval.Tool != tool.Name || approval.Arguments["text"] != "private arguments" ||
						approval.TargetAgentID != target || approval.Environment != "owner_credentials" || approval.BindingID != tool.BindingID || approval.BindingDigest != tool.Digest ||
						approval.CallKey != opts.IdempotencyKey || approval.CallKey == "intent" || approval.CallKey == "") {
						t.Error("authorization did not bind real callback parameters")
					}
					if mode == "ambiguous" && calls == 1 {
						return nil, errors.New("lost reply")
					}
					return openlinker.RuntimeRunSummary{RunID: childID, Status: openlinker.RuntimeRunRunning}, nil
				},
				ReadRun: func(context.Context, string) (*openlinker.RuntimeDelegatedRun, error) {
					return &openlinker.RuntimeDelegatedRun{RuntimeRunSummary: openlinker.RuntimeRunSummary{RunID: childID, Status: openlinker.RuntimeRunSuccess}, Output: map[string]any{"ok": true}}, nil
				},
			}, nil)
			if mode == "missing" && err != nil {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			args := []byte(`{"request_key":"intent","arguments":{"text":"private arguments"}}`)
			for i := 0; i < 2; i++ {
				_, err = b.callTool(tool.Name, args)
				expected := (mode == "approve" || mode == "fixed" || mode == "ambiguous" && i == 1)
				if expected != (err == nil) {
					t.Fatalf("callback %d: %v", i, err)
				}
			}
			if _, err = b.callTool(tool.Name, []byte(`{"request_key":"intent","arguments":{"text":"changed"}}`)); err == nil {
				t.Fatal("changed inputs reused request key")
			}
			if mode != "fixed" {
				raw, _ := json.Marshal(map[string]any{"target_agent_id": targetID, "input": map[string]any{"text": "bypass"}, "request_key": "direct"})
				if _, err = b.call("delegate_agent", raw); err == nil {
					t.Fatal("plain delegation bypassed bound policy")
				}
			}
			wantCalls, wantAsks := 0, 0
			if mode == "approve" || mode == "fixed" {
				wantCalls = 1
			}
			if mode == "ambiguous" {
				wantCalls = 2
			}
			if slices.Contains([]string{"approve", "ambiguous", "deny", "unavailable"}, mode) {
				wantAsks = 1
			}
			if calls != wantCalls || asks != wantAsks {
				t.Fatalf("calls=%d asks=%d", calls, asks)
			}
			if err = b.EnsureComplete(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInteractionProviderCapabilityMatrix(t *testing.T) {
	for _, v := range []struct {
		provider, version string
		supported         bool
	}{
		{"codex", "0.180.0", true}, {"claude", "2.1.358", true}, {"codex", "0.153.0", false}, {"codex", "0.180.1", false},
		{"claude", "2.1.259", false}, {"command", "0.180.0", false}, {"browser", "", false},
	} {
		features, err := InteractionFeatures(v.provider, v.version)
		if (err == nil) != v.supported {
			t.Errorf("%+v, %v", v, err)
		}
		if v.supported && (!slices.Contains(features, openlinker.RuntimeInteractionFeature) || !slices.Contains(features, openlinker.RuntimeQuestionFeature) ||
			!slices.Contains(features, openlinker.RuntimeBoundMCPInteractionFeature) || slices.Contains(features, openlinker.RuntimeSandboxToolInteractionFeature)) {
			t.Fatal("unverified host policy")
		}
		if !v.supported && len(features) > 0 {
			t.Fatal("unsupported host advertised interactions")
		}
	}
	base := interactiveCallbacks()
	base.Policy.CanWait = false
	if base.OffersQuestion() {
		t.Fatal("synchronous provider advertised question")
	}
	base.Policy.CanWait = true
	if base.OffersQuestion() {
		t.Fatal("missing callback advertised question")
	}
}
