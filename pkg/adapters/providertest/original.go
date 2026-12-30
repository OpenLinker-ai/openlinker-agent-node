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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type OriginalProfile struct {
	Provider, Bin, Model, Workspace, Base, Mode string
	Env                                         map[string]string
}

func originalProfile(t *testing.T, p, base, mode string) OriginalProfile {
	t.Helper()
	if os.Getenv("OPENLINKER_TEST_NATIVE_"+strings.ToUpper(p)+"_EXECUTABLE") == "" {
		t.Skip("requires installed native provider and isolated loopback acceptance")
	}
	if !fixtureEndpoint(base) {
		t.Fatal("requires isolated loopback acceptance")
	}
	bin, model, workspace := NativeAgent(t, p)
	t.Setenv("CODEX_API_KEY", "local-synthetic")
	t.Setenv("ANTHROPIC_API_KEY", "local-synthetic")
	t.Setenv("ANTHROPIC_API_KEY_FILE", "")
	t.Setenv("CODEX_API_KEY_FILE", "")
	t.Setenv("OPENLINKER_AGENT_INTERACTIONS", "")
	env := map[string]string{"OPENLINKER_AGENT_INSTRUCTION_FILE": os.Getenv("OPENLINKER_AGENT_INSTRUCTION_FILE"), "OPENLINKER_SKILL_PACKAGES_DISABLED": "true",
		"OPENLINKER_AGENT_READONLY_BASE_URL": base + "/v1", "OPENLINKER_AGENT_READONLY_MODEL": model, "OPENLINKER_AGENT_READONLY_ROOT": filepath.Join(t.TempDir(), "private")}
	if p == "claude" {
		env["OPENLINKER_AGENT_CLAUDE_BASE_URL"] = base
	}
	switch mode {
	case "dual", "child":
		env["OPENLINKER_AGENT_DELEGATION_READONLY"] = "true"
		if mode == "dual" {
			env["OPENLINKER_AGENT_DELEGATION_BATCH"] = "true"
		}
	default:
		env["OPENLINKER_AGENT_FRESH_SESSIONS"] = "true"
		if mode == "files" {
			env["OPENLINKER_AGENT_PROPOSAL_FILES"] = "true"
		}
		if mode == "wrong-model" {
			env["OPENLINKER_AGENT_READONLY_MODEL"] = "other-model"
		}
	}
	return OriginalProfile{Provider: p, Bin: bin, Model: model, Workspace: workspace, Base: base, Mode: mode, Env: env}
}

func OriginalEnrollment(t *testing.T, check func(*testing.T, OriginalProfile) ([]string, error)) {
	for _, p := range []string{"codex", "claude"} {
		t.Run(p, func(t *testing.T) {
			for _, variant := range []string{"session", "dual", "files", "child", "wrong-model"} {
				t.Run(variant, func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						t.Error("unexpected model request during native preflight or after source change")
						w.WriteHeader(400)
					}))
					t.Cleanup(server.Close)
					h := originalProfile(t, p, server.URL, variant)
					f, err := check(t, h)
					token, ok := openlinker.RuntimeNativeIsolationBinding(f)
					if variant == "wrong-model" {
						if err == nil || ok || slices.Contains(f, openlinker.RuntimeFreshSessionFeature) {
							t.Fatal("different model enabled protected profile")
						}
						return
					}
					if err != nil || !ok || token == "" {
						t.Fatalf("unavailable native binding (%T)", err)
					}
					child := variant == "child" || variant == "dual"
					for feature, want := range map[string]bool{
						openlinker.RuntimeDelegatedRunReadFeature: true, openlinker.RuntimeFreshSessionFeature: !child, openlinker.RuntimeReadOnlyInputFeature: variant == "files",
						openlinker.RuntimeDelegationReadOnlyFeature: child, openlinker.RuntimeDelegationBatchFeature: child, openlinker.RuntimeDelegationParentFeature: variant == "dual", openlinker.RuntimeDelegationJoinPendingFeature: child,
					} {
						if slices.Contains(f, feature) != want {
							t.Errorf("incorrect advertised feature %s", feature)
						}
					}
					for _, feature := range f {
						if strings.HasPrefix(feature, "skill_packages.") || strings.Contains(feature, h.Workspace) || strings.Contains(feature, "VERIFIED_ORIGINAL_") {
							t.Fatal("unsupported source or disclosed material")
						}
					}
				})
			}
		})
	}
}

func originalRequest(raw []byte, provider, model, original string) bool {
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil || data["model"] != model || strings.Count(string(raw), original) != 1 {
		return false
	}
	contains := func(v any, want string) bool {
		if text, ok := v.(string); ok {
			return strings.Contains(text, want)
		}
		blocks, _ := v.([]any)
		for _, b := range blocks {
			entry, _ := b.(map[string]any)
			text, _ := entry["text"].(string)
			if (entry["type"] == "text" || entry["type"] == "input_text") && strings.Contains(text, want) {
				return true
			}
		}
		return false
	}
	input, _ := data["input"].([]any)
	trusted, user := false, false
	if provider == "claude" {
		input, _ = data["messages"].([]any)
		trusted = contains(data["system"], original)
	}
	for _, part := range input {
		message, _ := part.(map[string]any)
		if message["role"] == "developer" && provider == "codex" && contains(message["content"], original) {
			trusted = true
		}
		if message["role"] == "user" && contains(message["content"], agentprompt.RuntimePrefix(provider)) && contains(message["content"], "fixture work") {
			user = true
		}
	}
	return trusted && user
}

func OriginalProvider(t *testing.T, run func(*testing.T, OriginalProfile, context.Context) (openlinker.RuntimeResult, error)) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			var requests atomic.Int32
			route, model := "/v1/responses", "gpt-5.4"
			if provider == "claude" {
				route = "/v1/messages"
				model = "claude-sonnet-4-6"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != route {
					http.NotFound(w, r)
					return
				}
				requests.Add(1)
				raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
				if err != nil || !originalRequest(raw, provider, model, "VERIFIED_ORIGINAL_"+strings.ToUpper(provider)+"_INSTRUCTIONS_6") {
					t.Error("original instructions, runtime task or model not bound")
					w.WriteHeader(400)
					return
				}
				if provider == "claude" {
					ClaudeFixtureEvents(w, 1, map[string]any{"type": "text", "text": "fixture complete"}, false)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				content := map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "phase": "final_answer", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "fixture complete", "annotations": []any{}}}}
				write := func(obj any) { raw, _ := json.Marshal(obj); fmt.Fprintf(w, "data: %s\n\n", raw) }
				write(map[string]any{"type": "response.created", "response": map[string]string{"id": "resp_1"}})
				write(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": content})
				write(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_1", "status": "completed", "output": []any{content}, "usage": map[string]int{"input_tokens": 20, "output_tokens": 10, "total_tokens": 30}}})
			}))
			t.Cleanup(server.Close)
			h := originalProfile(t, provider, server.URL, "session")
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			result, err := run(t, h, ctx)
			if err != nil || result.Status != "success" || requests.Load() != 1 {
				t.Fatalf("ordinary request failed (%T, requests=%d)", err, requests.Load())
			}
		})
	}
}
