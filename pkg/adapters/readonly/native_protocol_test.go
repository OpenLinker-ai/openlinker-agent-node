package readonly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestNextNativeUnverifiedOperator(t *testing.T) {
	s, c := nextModel(t)
	agent := t.TempDir()
	file := filepath.Join(agent, "AGENTS.md")
	if err := os.WriteFile(file, []byte("trusted"), 0600); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(program, []byte("not a provider"), 0700); err != nil {
		t.Fatal(err)
	}
	if v, err := NativeVersion("codex", program); err == nil || v != "" {
		t.Fatal("unverified operator version accepted")
	}
	c.Model = "gpt-5.4"
	c.Native = NativeConfig{Provider: "codex", Version: "0.180.0", Workspace: agent, InstructionFile: file, Instructions: "trusted", Executable: program}
	for _, alter := range []func(*NativeConfig){
		func(*NativeConfig) {}, func(p *NativeConfig) { p.Version = "other" }, func(p *NativeConfig) { p.Instructions = "" }, func(p *NativeConfig) { p.InstructionFile = "AGENTS.md" },
		func(p *NativeConfig) { p.Provider = "custom" }, func(p *NativeConfig) { p.Workspace = t.TempDir() }, func(p *NativeConfig) { p.Verify = func() error { return errors.New("incomplete source") } },
	} {
		cfg := c
		alter(&cfg.Native)
		if v, err := NativeBinding(cfg, "node_readonly_v1"); err == nil || v != "" {
			t.Fatal("unverifiable native configuration got an enrollment receipt")
		}
		if v, err := Open(t.Context(), cfg, "node_readonly_v1"); err == nil || v != nil {
			t.Fatal("unverifiable native operator available")
		}
	}
	if s.preflight != 0 || len(s.calls()) > 0 {
		t.Fatal("unverified provider contacted a service")
	}
}

func nativeSuccess(provider, output string) []byte {
	answer, _ := json.Marshal(output)
	if provider == "codex" {
		return fmt.Appendf(nil, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.4","output":[{"type":"message","status":"completed","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":%s,"annotations":[]}]}],"usage":{"output_tokens":2}}`, answer)
	}
	return fmt.Appendf(nil, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":%s}],"stop_reason":"end_turn","usage":{"output_tokens":2}}`, answer)
}

func TestNextNativeTextOnlyResponse(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		model := "gpt-5.4"
		if provider == "claude" {
			model = "claude-sonnet-4-6"
		}
		good := string(nativeSuccess(provider, "approved answer"))
		if text, err := nativeAnswer(provider, model, []byte(good), 20); err != nil || text != "approved answer" {
			t.Fatalf("valid text lost: %v", err)
		}
		if _, err := nativeAnswer(provider, model, []byte(good), 2); err == nil {
			t.Fatal("over limit")
		}
		cases := []string{`{}`, good + good, strings.ReplaceAll(good, "assistant", "user"), strings.ReplaceAll(good, model, "other"), strings.Replace(good, `"content":[`, `"content":[{"type":"tool_use","name":"forbidden"},`, 1), strings.Replace(good, `"content":`, `"tool_calls":[{}],"content":`, 1), strings.Replace(good, `"content":`, `"content":[],"content":`, 1), strings.Replace(good, `"usage":`, `"error":{"code":"denied"},"usage":`, 1), strings.Replace(good, "approved answer", " ", 1), strings.Replace(good, `"text":"approved answer"`, `"text":"approved answer","tool_use":"bad"`, 1)}
		if provider == "codex" {
			for _, field := range []string{`"tools":[{"type":"function"}]`, `"tools":false`, `"background":1`, `"store":true`, `"previous_response_id":"other"`, `"parallel_tool_calls":true,"tool_choice":"required"`} {
				cases = append(cases, strings.Replace(good, `"usage":`, field+`,"usage":`, 1))
			}
			cases = append(cases, strings.Replace(good, "completed", "incomplete", 1), strings.Replace(good, `"output":[`, `"output":[{"type":"function_call"},`, 1))
		} else {
			cases = append(cases, strings.Replace(good, "end_turn", "tool_use", 1))
		}
		for i, raw := range cases {
			if v, err := nativeAnswer(provider, model, []byte(raw), 20); err == nil || v != "" {
				t.Errorf("%s accepted unsupported provider result %d", provider, i)
			}
		}
	}
}

func TestNextNativeProviderWire(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		cfg := Config{Native: NativeConfig{Provider: provider, Instructions: "original instruction"}}
		if provider == "codex" {
			cfg.Model = "gpt-5.4"
		} else {
			cfg.Model = "claude-sonnet-4-6"
		}
		good := nativeAgentRequest(cfg, "/private/unit", "work here")
		prompt, err := nativeDirectives(cfg, good, "work here", "/private/unit")
		if err != nil || !strings.Contains(prompt, "original instruction") || strings.Contains(prompt, "/private/unit") {
			t.Fatal("valid native directive missing or unsafe")
		}
		for i, invalid := range [][]byte{
			bytes.Replace(good, []byte("original instruction"), []byte("other"), 1),
			bytes.Replace(good, []byte("work here"), []byte("private history"), 1),
			bytes.Replace(good, []byte(cfg.Model), []byte("changed"), 1),
			bytes.Replace(good, []byte(`"tools":[]`), []byte(`"tools":[{"type":"function","name":"new_tool"}]`), 1),
			bytes.Replace(good, []byte(`"tools":[]`), []byte(`"tools":[],"previous_response_id":"private"`), 1),
			bytes.Replace(good, []byte(`"tools":[]`), []byte(`"tools":[],"tools":[]`), 1),
			bytes.Replace(good, []byte(`"tools":[]`), []byte(`"tools":[],"plugins":[{}]`), 1),
		} {
			if _, err = nativeDirectives(cfg, invalid, "work here", "/private/unit"); err == nil {
				t.Errorf("%s accepted unknown native capability %d", provider, i)
			}
		}
	}
}

func nativeAgentRequest(cfg Config, root, prompt string) []byte {
	p := cfg.Native
	d := map[string]any{"model": cfg.Model, "tools": []any{}, "stream": true}
	if p.Provider == "claude" {
		d["messages"] = []any{map[string]any{"role": "user", "content": []any{map[string]string{"type": "text", "text": prompt}}}}
		d["system"] = []any{map[string]string{"type": "text", "text": "provider"}, map[string]string{"type": "text", "text": p.Instructions}}
	} else {
		d["store"] = false
		d["input"] = []any{map[string]any{"role": "developer", "type": "message", "content": []any{map[string]string{"type": "input_text", "text": "provider " + root}, map[string]string{"type": "input_text", "text": p.Instructions}}}, map[string]any{"role": "user", "type": "message", "content": []any{map[string]string{"type": "input_text", "text": prompt}}}}
	}
	raw, _ := json.Marshal(d)
	return raw
}

func TestNextNativeInstalledBoundary(t *testing.T) {
	for _, pair := range []struct{ provider, model, version, file, route string }{{"codex", "gpt-5.4", "0.180.0", "AGENTS.md", "/v1/responses"}, {"claude", "claude-sonnet-4-6", "2.1.358", "CLAUDE.md", "/v1/messages"}} {
		t.Run(pair.provider, func(t *testing.T) {
			exe := os.Getenv("OPENLINKER_TEST_NATIVE_" + strings.ToUpper(pair.provider) + "_EXECUTABLE")
			if exe == "" {
				t.Skip("requires installed native provider and isolated loopback acceptance")
			}
			if pair.provider == "codex" {
				nativeReadControl(t)
			}
			original := "VERIFIED_ORIGINAL_" + strings.ToUpper(pair.provider) + "_INSTRUCTIONS_6\n保持检查顺序。"
			const other = "other-private-origin-9fbef"
			t.Setenv("OPENLINKER_AGENT_TOKEN", other)
			t.Setenv("MCP_TOKEN", other)
			var lock sync.Mutex
			var payloads []string
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != pair.route || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
					t.Error("wrong endpoint or forwarded private credential")
					w.WriteHeader(400)
					return
				}
				raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
				var data map[string]any
				if err != nil || json.Unmarshal(raw, &data) != nil || data["model"] != pair.model {
					t.Error("model not independently bound")
					w.WriteHeader(400)
					return
				}
				name := "instructions"
				if pair.provider == "claude" {
					name = "system"
				}
				system, _ := data[name].(string)
				if strings.Count(system, original) != 1 {
					t.Error("missing or modified operator instructions")
				}
				for _, p := range []string{other, `"tools":`, `"metadata":`, `"previous_response_id":`, `"tool_choice":`, `"client_metadata":`, `"session_id":`, `"prompt_cache_key":`, os.TempDir()} {
					if strings.Contains(string(raw), p) {
						t.Error("unexpected private state at model")
					}
				}
				if !strings.Contains(string(raw), strings.Split(agentprompt.RuntimePrefix(pair.provider), "\n")[0]) {
					t.Error("operator runtime prefix lost")
				}
				lock.Lock()
				payloads = append(payloads, string(raw))
				lock.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.Write(nativeSuccess(pair.provider, "native answer"))
			}))
			t.Cleanup(model.Close)
			assertCalls := func(want int) []string {
				t.Helper()
				lock.Lock()
				defer lock.Unlock()
				if len(payloads) != want {
					t.Fatalf("got %d requests, expected %d", len(payloads), want)
				}
				return append([]string(nil), payloads...)
			}
			work := t.TempDir()
			file := filepath.Join(work, pair.file)
			if os.WriteFile(file, []byte(original), 0600) != nil || os.WriteFile(filepath.Join(work, "private"), []byte(other), 0600) != nil {
				t.Fatal("fixture unavailable")
			}
			deny := false
			cfg := Config{Native: NativeConfig{Provider: pair.provider, Version: pair.version, Instructions: original, Executable: exe, InstructionFile: file, Workspace: work, Verify: func() error {
				if deny {
					return errRequest
				}
				return nil
			}}, Model: pair.model, BaseURL: model.URL + "/v1", Root: filepath.Join(t.TempDir(), "private"), Fresh: true, Files: true, Child: true}
			approval, err := NativeBinding(cfg, "node_readonly_v1")
			if err != nil || !strings.HasPrefix(approval, "native_binding.v1.") {
				t.Fatal("missing offline native enrollment")
			}
			otherPolicy := cfg
			otherPolicy.Child = false
			for _, alt := range []Config{otherPolicy, func() Config { c := cfg; c.BaseURL = "http://127.0.0.1:1/v1"; return c }()} {
				b, err := NativeBinding(alt, "node_readonly_v1")
				if err != nil || b == approval {
					t.Fatal("policy is not bound to the enrollment")
				}
			}
			c, err := Open(t.Context(), cfg, "node_readonly_v1")
			if err != nil || c.NativeBinding() != approval {
				t.Fatalf("native preflight failed: %v", err)
			}
			assertCalls(0)
			r := nextRequest()
			proof := ""
			r.Confirm = func(ctx context.Context, id, ch string) error {
				if proof != "" && proof != id || ch != "node_readonly_v1" {
					t.Error("private root identity changed")
				}
				proof = id
				return nil
			}
			if ans, err := c.Execute(t.Context(), r); err != nil || ans != "native answer" || proof == "" {
				t.Fatalf("first native turn: %v", err)
			}
			assertCalls(1)
			files, material := nextFiles(t)
			files.Receive = func(ctx context.Context, receive func(context.Context, openlinker.RuntimeReadOnlyInput, int64, []byte) error) error {
				return nextFeed(ctx, files, material, receive)
			}
			if ans, err := c.Execute(t.Context(), files); err != nil || ans != "native answer" {
				t.Fatalf("materials: %v", err)
			}
			if !strings.Contains(assertCalls(2)[1], "image/png") {
				t.Fatal("verified image missing")
			}
			child := nextRequest()
			child.Input = map[string]any{"message": "child request"}
			child.Child = true
			child.Session = nil
			if ans, err := c.Execute(t.Context(), child); err != nil || ans != "native answer" {
				t.Fatalf("child: %v", err)
			}
			if !strings.Contains(assertCalls(3)[2], "child request") {
				t.Fatal("missing child input")
			}
			impostor := filepath.Join(t.TempDir(), pair.provider)
			if os.WriteFile(impostor, []byte("invalid"), 0700) != nil {
				t.Fatal("missing replacement test provider")
			}
			c.config.Native.Executable = impostor
			stale := nextRequest()
			started := false
			stale.Confirm = func(context.Context, string, string) error {
				started = true
				return nil
			}
			if _, err = c.Execute(t.Context(), stale); err == nil || started {
				t.Error("provider changed before confirmation")
			}
			c.config.Native.Executable = exe
			deny = true
			if _, err = c.Execute(t.Context(), child); err == nil {
				t.Fatal("changed authority accepted")
			}
			deny = false
			if os.WriteFile(file, []byte("other"), 0600) != nil {
				t.Fatal("cannot replace instruction fixture")
			}
			if _, err = c.Execute(t.Context(), r); err == nil {
				t.Fatal("changed instructions accepted")
			}
			assertCalls(3)
		})
	}
}
