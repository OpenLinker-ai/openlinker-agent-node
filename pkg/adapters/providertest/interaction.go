package providertest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type InteractionCase struct {
	Name, Model, Bin, Proxy, URL, Workspace, Home, RunID string
	Env                                                  []string
	Snapshot                                             agentdelegation.BoundSnapshot
	Callbacks                                            agentdelegation.Callbacks
	Emit                                                 func(string, any) error
}

func InstalledInteractions(t *testing.T, run func(*testing.T, InteractionCase) (openlinker.RuntimeResult, error)) {
	t.Helper()
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			bin := os.Getenv("OPENLINKER_TEST_NATIVE_" + strings.ToUpper(name) + "_BIN")
			if bin == "" {
				t.Skip("set the installed local CLI path for provider interaction acceptance")
			}
			tool := agentdelegation.BoundTool{BindingID: "11111111-1111-4111-8111-111111111111", TargetID: "22222222-2222-4222-8222-222222222222", Digest: strings.Repeat("a", 64),
				Name: "mcp_22222222222242228222222222222222", Title: "Synthetic lookup", Description: "Look up a fixture", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}}
			c, verify := interactionModel(t, name, bin, tool)
			var requests, executions atomic.Int32
			interactions := agentdelegation.Interactions{Policy: openlinker.RuntimeInteractionPolicy{Mode: "configured", Version: 1, CanWait: true, Question: true, BoundMCP: "ask", SandboxTool: "fixed"}}
			interactions.Request = func(ctx context.Context, r openlinker.RuntimeInteractionRequest) (openlinker.RuntimeInteractionResult, error) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 30*time.Second || !time.Now().Before(deadline) {
					t.Error("invalid interaction budget")
				}
				switch requests.Add(1) {
				case 1:
					if r.Kind != "question" || r.Prompt != "PRIVATE-QUESTION" {
						t.Error("prompt lost")
					}
					return openlinker.RuntimeInteractionResult{Decision: "answer", Answer: "PRIVATE-REPLY"}, nil
				case 2:
					if r.Kind != "approval" || r.Arguments["text"] != "PRIVATE-ARGUMENTS" || r.BindingID != tool.BindingID || r.CallKey == "" || r.TargetAgentID != tool.TargetID {
						t.Error("approval lost the effective operation")
					}
					return openlinker.RuntimeInteractionResult{Decision: "approve"}, nil
				default:
					return openlinker.RuntimeInteractionResult{Decision: "deny"}, nil
				}
			}
			const childID = "33333333-3333-4333-8333-333333333333"
			c.Callbacks = agentdelegation.Callbacks{Interactions: interactions,
				CallAgent: func(ctx context.Context, target string, input any, options openlinker.RuntimeCallOptions) (any, error) {
					if requests.Load() != 2 || target != tool.TargetID || input.(map[string]any)["text"] != "PRIVATE-ARGUMENTS" || options.Metadata == nil {
						t.Error("tool called without exact approval")
					}
					executions.Add(1)
					return openlinker.RuntimeRunSummary{RunID: childID, Status: openlinker.RuntimeRunRunning}, nil
				},
				ReadRun: func(context.Context, string) (*openlinker.RuntimeDelegatedRun, error) {
					return &openlinker.RuntimeDelegatedRun{RuntimeRunSummary: openlinker.RuntimeRunSummary{RunID: childID, Status: openlinker.RuntimeRunSuccess}, Output: map[string]any{"text": "TOOL-SUCCEEDED"}}, nil
				},
			}
			c.Emit = func(kind string, payload any) error {
				raw, _ := json.Marshal(payload)
				if strings.Contains(string(raw), "PRIVATE-") {
					t.Error("interaction content leaked via " + kind)
				}
				return nil
			}
			result, err := run(t, c)
			if err != nil || result.Error != nil || requests.Load() != 3 || executions.Load() != 1 {
				t.Fatalf("interactions=%d executions=%d provider error=%v transport error=%v", requests.Load(), executions.Load(), result.Error, err)
			}
			verify()
		})
	}
}

func interactionModel(t *testing.T, name, bin string, tool agentdelegation.BoundTool) (InteractionCase, func()) {
	t.Helper()
	home := t.TempDir()
	c := InteractionCase{Name: name, Bin: bin, Home: home, Workspace: t.TempDir(), Proxy: filepath.Join(t.TempDir(), "proxy"), RunID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"}
	WriteMCPFixture(t, c.Proxy, name)
	c.Snapshot = agentdelegation.BoundSnapshot{Schema: 1, Tools: []agentdelegation.BoundTool{tool}}
	var modelMu sync.Mutex
	step := 0
	var sawReply, sawOutput, sawRejection bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			fmt.Fprint(w, `{"models":[]}`)
			return
		}
		if strings.Contains(r.URL.Path, "count_tokens") {
			fmt.Fprint(w, `{"input_tokens":20}`)
			return
		}
		if !strings.Contains(r.URL.Path, "responses") && !strings.Contains(r.URL.Path, "messages") {
			http.NotFound(w, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			t.Error("loopback model request could not be read")
			return
		}
		modelMu.Lock()
		defer modelMu.Unlock()
		step++
		if strings.Contains(string(raw), tool.Digest) || strings.Contains(string(raw), tool.BindingID) {
			t.Error("model received private binding authority")
		}
		turn := step
		if name == "codex" {
			turn--
		}
		toolName := tool.Name
		args := map[string]any{"arguments": map[string]any{"text": "PRIVATE-ARGUMENTS"}, "request_key": fmt.Sprintf("intent-%d", turn)}
		switch turn {
		case 1:
			toolName = "ask_user"
			args = map[string]any{"prompt": "PRIVATE-QUESTION", "request_key": "question"}
		case 2:
			sawReply = strings.Contains(string(raw), "PRIVATE-REPLY")
		case 3:
			sawOutput = strings.Contains(string(raw), "TOOL-SUCCEEDED")
		case 4:
			sawRejection = strings.Contains(string(raw), "not approved")
		}
		id := fmt.Sprintf("fixture_%d", step)
		if name == "claude" {
			content := map[string]any{"type": "text", "text": "fixture complete"}
			if turn < 4 {
				content = map[string]any{"type": "tool_use", "id": id, "name": "mcp__openlinker_delegation__" + toolName, "input": args}
			}
			ClaudeFixtureEvents(w, step, content, turn < 4)
			return
		}
		content := map[string]any{"id": id, "type": "message", "role": "assistant", "phase": "final_answer", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "fixture complete", "annotations": []any{}}}}
		if turn == 0 {
			content = map[string]any{"type": "tool_search_call", "call_id": id, "execution": "client", "arguments": map[string]any{"query": "openlinker_delegation ask_user " + tool.Name}}
		} else if turn < 4 {
			encoded, _ := json.Marshal(args)
			content = map[string]any{"type": "function_call", "call_id": id, "namespace": "mcp__openlinker_delegation", "name": toolName, "arguments": string(encoded)}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(v any) { encoded, _ := json.Marshal(v); fmt.Fprintf(w, "data: %s\n\n", encoded) }
		emit(map[string]any{"type": "response.created", "response": map[string]any{"id": "response_" + id}})
		emit(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": content})
		emit(map[string]any{"type": "response.completed", "response": map[string]any{"id": "response_" + id, "status": "completed", "output": []any{content}, "usage": map[string]any{"input_tokens": 20, "output_tokens": 10, "total_tokens": 30}}})
	}))
	t.Cleanup(server.Close)
	conf := filepath.Join(home, "."+name)
	if err := os.Mkdir(conf, 0700); err != nil {
		t.Fatal(err)
	}
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + os.TempDir(), "NO_PROXY=127.0.0.1,localhost,::1", "HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY="}
	c.Model = "gpt-5.4"
	c.URL = server.URL + "/v1"
	if name == "codex" {
		c.Env = append(c.Env, "CODEX_HOME="+conf, "CODEX_API_KEY=local-fixture-key")
	} else {
		c.Model = "claude-sonnet-4-6"
		c.URL = server.URL
		c.Env = append(c.Env, "CLAUDE_CONFIG_DIR="+conf, "ANTHROPIC_BASE_URL="+server.URL, "ANTHROPIC_API_KEY=local-fixture-key", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_TMPDIR="+os.TempDir())
	}
	return c, func() {
		t.Helper()
		modelMu.Lock()
		defer modelMu.Unlock()
		if !sawReply || !sawOutput || !sawRejection {
			t.Errorf("model requests=%d saw reply=%v saw tool=%v saw denial=%v", step, sawReply, sawOutput, sawRejection)
		}
	}
}

type LiveHost struct {
	Platform, Mode, Provider, Agent, Token, Node string
	Tool                                         agentdelegation.BoundTool
}

func InteractionHost(t *testing.T, run func(context.Context, LiveHost, InteractionCase) error) {
	t.Helper()
	if os.Getenv("OPENLINKER_TEST_INTERACTION_HOST") != "1" {
		t.Skip("invoked by the Core interaction host integration test")
	}
	var h LiveHost
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 65536)).Decode(&h); err != nil {
		t.Fatal(err)
	}
	if (h.Provider != "codex" && h.Provider != "claude") || !strings.HasPrefix(h.Platform, "http://127.0.0.1:") || h.Tool.Name == "" {
		t.Fatal("invalid loopback host fixture")
	}
	bin := os.Getenv("OPENLINKER_TEST_NATIVE_" + strings.ToUpper(h.Provider) + "_BIN")
	if bin == "" {
		t.Fatal("missing CLI path")
	}
	c, verify := interactionModel(t, h.Provider, bin, h.Tool)
	for _, entry := range c.Env {
		key, value, _ := strings.Cut(entry, "=")
		t.Setenv(key, value)
	}
	t.Setenv(agentdelegation.InteractionEnv, "true")
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()
	if err := run(ctx, h, c); err != nil && err != context.Canceled {
		t.Fatal(err)
	}
	verify()
}
