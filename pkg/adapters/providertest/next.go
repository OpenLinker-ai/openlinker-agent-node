package providertest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/wirejson"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type NextHostConfig struct {
	Platform, Mode, Provider, Agent, Token, Node, Role string
	ProviderURL, EvidenceDir, Source                   string
	Batch                                              openlinker.RuntimeDelegateBatchRequest
	Wait                                               bool
	Targets                                            []string
	Bin, Proxy, Model, Workspace, ModelBase            string `json:"-"`
}

func fixtureEndpoint(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || value != "http://127.0.0.1:"+u.Port() {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535
}

func NextHost(t *testing.T, run func(context.Context, NextHostConfig, map[string]string) error) {
	t.Helper()
	if os.Getenv("OPENLINKER_TEST_NEXT_HOST") != "1" {
		t.Skip("invoked by Core production host acceptance")
	}
	var h NextHostConfig
	decoder := json.NewDecoder(io.LimitReader(os.Stdin, 256<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&h) != nil || !fixtureEndpoint(h.Platform) || h.ProviderURL != "" && !fixtureEndpoint(h.ProviderURL) ||
		h.Mode != "pull" && h.Mode != "ws" || h.Token == "" || h.Agent == "" || h.Node == "" {
		t.Fatal("invalid local production host parameters")
	}
	if h.Provider == "" {
		h.Provider = "codex"
	}
	env := map[string]string{
		"OPENLINKER_AGENT_TOKEN": h.Token, "OPENLINKER_AGENT_ID": h.Agent, "OPENLINKER_NODE_ID": h.Node,
		"OPENLINKER_URL": h.Platform, "CODEX_API_KEY": "local-fixture-key", "ANTHROPIC_API_KEY": "local-fixture-key",
	}
	switch h.Role {
	case "artifact":
		if h.ProviderURL == "" {
			t.Fatal("missing local HTTP provider")
		}
		h.Provider = "http"
		env["OPENLINKER_AGENT_ARTIFACT_TEXT_SOURCE"] = h.Source
	case "session", "child":
		if h.ProviderURL == "" {
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/models/isolated-test":
					fmt.Fprint(w, `{"id":"isolated-test"}`)
				case "POST /v1/chat/completions":
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						w.WriteHeader(400)
						return
					}
					fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"isolated result"}}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(model.Close)
			h.ProviderURL = model.URL
		}
		if h.EvidenceDir == "" {
			h.EvidenceDir = filepath.Join(t.TempDir(), "readonly")
		}
		env["OPENLINKER_AGENT_READONLY_BASE_URL"] = h.ProviderURL + "/v1"
		env["OPENLINKER_AGENT_READONLY_ROOT"] = h.EvidenceDir
		env["OPENLINKER_AGENT_READONLY_MODEL"] = "isolated-test"
		if h.Role == "session" {
			env["OPENLINKER_AGENT_FRESH_SESSIONS"] = "true"
			env["OPENLINKER_AGENT_PROPOSAL_FILES"] = "true"
		} else {
			env["OPENLINKER_AGENT_DELEGATION_READONLY"] = "true"
		}
	case "parent":
		if h.ProviderURL != "" || len(h.Batch.Children) < 2 || len(h.Batch.Children) > 4 || h.Batch.RequestKey == "" {
			t.Fatal("missing local approved batch")
		}
		env["OPENLINKER_AGENT_DELEGATION_BATCH"] = "true"
	default:
		t.Fatal("unsupported fixture role")
	}
	if h.Role != "artifact" {
		prepareNextHost(t, &h)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 165*time.Second)
	defer cancel()
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()
	if err := run(ctx, h, env); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func prepareNextHost(t *testing.T, h *NextHostConfig) {
	t.Helper()
	if h.Provider != "codex" && h.Provider != "claude" {
		t.Fatal("unknown provider")
	}
	h.Bin = os.Getenv("OPENLINKER_TEST_NATIVE_" + strings.ToUpper(h.Provider) + "_BIN")
	if !filepath.IsAbs(h.Bin) {
		t.Fatal("missing installed native provider path")
	}
	h.Proxy = filepath.Join(t.TempDir(), "proxy")
	WriteMCPFixture(t, h.Proxy, h.Provider)
	home := t.TempDir()
	h.Workspace = t.TempDir()
	for k, v := range map[string]string{
		"HOME": home, "CODEX_HOME": filepath.Join(home, ".codex"), "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
		"CODEX_API_KEY": "local-fixture-key", "ANTHROPIC_API_KEY": "local-fixture-key",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "CLAUDE_CODE_TMPDIR": os.TempDir(), "DISABLE_AUTOUPDATER": "1",
		"NO_PROXY": "localhost,127.0.0.1,::1", "HTTP_PROXY": "", "HTTPS_PROXY": "", "ALL_PROXY": "",
	} {
		t.Setenv(k, v)
	}
	for _, folder := range []string{".claude", ".codex"} {
		if err := os.Mkdir(filepath.Join(home, folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if h.Role == "parent" {
		if len(h.Targets) == 0 {
			for _, child := range h.Batch.Children {
				h.Targets = append(h.Targets, child.TargetRef)
			}
		}
		if err := agentdelegation.ValidateTargets(h.Targets); err != nil {
			t.Fatal(err)
		}
		h.ProviderURL = batchModel(t, *h)
	}
	h.Model = "gpt-5.4"
	h.ModelBase = h.ProviderURL + "/v1"
	if h.Provider == "claude" {
		h.Model = "claude-sonnet-4-6"
		quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
		script := "#!/bin/sh\nexport ANTHROPIC_BASE_URL=" + quote(h.ProviderURL) + " CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1 CLAUDE_CODE_TMPDIR=" + quote(os.TempDir()) + "\nexec " + quote(h.Bin) + " \"$@\"\n"
		h.Bin = filepath.Join(t.TempDir(), "claude")
		if err := os.WriteFile(h.Bin, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func InstalledBatch(t *testing.T, run func(*testing.T, NextHostConfig, agentdelegation.Callbacks) (openlinker.RuntimeResult, error)) {
	t.Helper()
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			if os.Getenv("OPENLINKER_TEST_NATIVE_"+strings.ToUpper(provider)+"_BIN") == "" {
				t.Skip("set installed CLI path for native batch acceptance")
			}
			const ref = "44444444-4444-4444-8444-444444444444"
			children := []openlinker.RuntimeDelegateBatchChild{
				{TargetRef: "22222222-2222-4222-8222-222222222222", Slot: "first", Input: map[string]any{"message": " first\n题 "}},
				{TargetRef: "33333333-3333-4333-8333-333333333333", Slot: "second", Input: map[string]any{"message": "second"}},
			}
			h := NextHostConfig{Role: "parent", Provider: provider, Wait: true, Batch: openlinker.RuntimeDelegateBatchRequest{
				RequestKey: "exact", MinParallel: 2, MaxParallel: 2, Join: "all", Children: children,
			}}
			prepareNextHost(t, &h)
			var calls, reads, waits atomic.Int32
			snapshot := func() *openlinker.RuntimeDelegatedBatch {
				return &openlinker.RuntimeDelegatedBatch{BatchRef: ref, Join: "all", Revision: 1, State: "succeeded", NextSeq: 2,
					Slots: []openlinker.RuntimeDelegatedBatchSlot{
						{Slot: "first", State: "succeeded", RunID: children[0].TargetRef, Output: map[string]any{"summary": "contribution A"}},
						{Slot: "second", State: "succeeded", RunID: children[1].TargetRef, Output: map[string]any{"summary": "contribution B"}},
					}}
			}
			forbidden := errors.New("batch incorrectly replaced by single operation")
			cb := agentdelegation.Callbacks{
				CallAgent: func(context.Context, string, any, openlinker.RuntimeCallOptions) (any, error) {
					t.Error(forbidden)
					return nil, forbidden
				},
				ReadRun: func(context.Context, string) (*openlinker.RuntimeDelegatedRun, error) {
					t.Error(forbidden)
					return nil, forbidden
				},
				Batches: agentdelegation.Batches{
					Delegate: func(ctx context.Context, r openlinker.RuntimeDelegateBatchRequest) (*openlinker.RuntimeDelegatedBatch, error) {
						calls.Add(1)
						if fixtureJSON(r) != fixtureJSON(h.Batch) {
							t.Error("approved input changed")
						}
						return snapshot(), nil
					},
					Get: func(_ context.Context, id string, after int64) (*openlinker.RuntimeDelegatedBatch, error) {
						reads.Add(1)
						if id != ref || after != 0 {
							t.Error("group lookup changed")
						}
						return snapshot(), nil
					},
					Wait: func(_ context.Context, id string, after, timeout int64) (*openlinker.RuntimeDelegatedBatch, error) {
						waits.Add(1)
						if id != ref || after != 2 || timeout < 1 || timeout > 30000 {
							t.Error("group wait changed")
						}
						return snapshot(), nil
					},
				},
			}
			result, err := run(t, h, cb)
			if err != nil || result.Error != nil || calls.Load() != 1 || reads.Load() != 1 || waits.Load() != 1 || !strings.Contains(fixtureJSON(result.Output), "parent result") {
				t.Fatalf("native delegation calls=%d reads=%d waits=%d provider=%v transport=%v", calls.Load(), reads.Load(), waits.Load(), result.Error, err)
			}
		})
	}
}

func lastSnapshot(data any, depth int) *openlinker.RuntimeDelegatedBatch {
	if depth > 16 {
		return nil
	}
	switch x := data.(type) {
	case string:
		if len(x) > 0 && (x[0] == '{' || x[0] == '[') {
			var nested any
			if json.Unmarshal([]byte(x), &nested) == nil {
				return lastSnapshot(nested, depth+1)
			}
		}
	case []any:
		for _, item := range slices.Backward(x) {
			if snapshot := lastSnapshot(item, depth+1); snapshot != nil {
				return snapshot
			}
		}
	case map[string]any:
		if x["batch_ref"] != nil && x["slots"] != nil && x["revision"] != nil {
			var snapshot openlinker.RuntimeDelegatedBatch
			raw, _ := json.Marshal(x)
			if json.Unmarshal(raw, &snapshot) == nil && snapshot.BatchRef != "" {
				return &snapshot
			}
		}
		for _, key := range []string{"messages", "input", "output", "content", "text"} {
			if snapshot := lastSnapshot(x[key], depth+1); snapshot != nil {
				return snapshot
			}
		}
	}
	return nil
}

func batchModel(t *testing.T, h NextHostConfig) string {
	t.Helper()
	var mu sync.Mutex
	step := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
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
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		var request any
		if err != nil || !wirejson.Valid(body) || json.Unmarshal(body, &request) != nil || h.Token != "" && bytes.Contains(body, []byte(h.Token)) {
			t.Error("unsafe or malformed local provider request")
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		step++
		turn := step
		if h.Provider == "codex" {
			turn--
		}
		tool := ""
		var args any
		switch {
		case turn == 1:
			tool = "delegate_batch"
			args = h.Batch
		case turn >= 2 && h.Wait:
			snapshot := lastSnapshot(request, 0)
			if snapshot == nil {
				t.Error("the native provider did not receive the group")
			} else if turn == 2 {
				tool = "get_delegated_batch"
				args = map[string]any{"batch_ref": snapshot.BatchRef, "after_seq": 0}
			} else if turn == 3 || turn < 40 && (snapshot.State == "running" || snapshot.State == "reserved") {
				tool = "wait_delegated_batch"
				args = map[string]any{"batch_ref": snapshot.BatchRef, "after_seq": snapshot.NextSeq, "timeout_ms": 1500}
			}
		}
		id := fmt.Sprintf("fixture_batch_%d", step)
		if h.Provider == "claude" {
			content := map[string]any{"type": "text", "text": "parent result"}
			if tool != "" {
				content = map[string]any{"type": "tool_use", "id": id, "name": "mcp__openlinker_delegation__" + tool, "input": args}
			}
			ClaudeFixtureEvents(w, step, content, tool != "")
			return
		}
		content := map[string]any{"id": id, "type": "message", "role": "assistant", "phase": "final_answer", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "parent result", "annotations": []any{}}}}
		if turn == 0 {
			content = map[string]any{"type": "tool_search_call", "call_id": id, "execution": "client", "arguments": map[string]any{"query": "openlinker_delegation delegate_batch get_delegated_batch wait_delegated_batch"}}
		} else if tool != "" {
			content = map[string]any{"type": "function_call", "call_id": id, "namespace": "mcp__openlinker_delegation", "name": tool, "arguments": fixtureJSON(args)}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(v any) { fmt.Fprintf(w, "data: %s\n\n", fixtureJSON(v)) }
		emit(map[string]any{"type": "response.created", "response": map[string]any{"id": "response_" + id}})
		emit(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": content})
		emit(map[string]any{"type": "response.completed", "response": map[string]any{"id": "response_" + id, "status": "completed", "output": []any{content}, "usage": map[string]int{"input_tokens": 20, "output_tokens": 10, "total_tokens": 30}}})
	}))
	t.Cleanup(server.Close)
	return server.URL
}
