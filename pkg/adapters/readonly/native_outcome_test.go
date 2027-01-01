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
	"sync/atomic"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func nativeTestModel(provider string) string {
	if provider == "codex" {
		return "gpt-5.4"
	}
	return "claude-sonnet-4-6"
}

func nativeReasoningReply(provider, text string, reasoning bool) []byte {
	answer, _ := json.Marshal(text)
	before := ""
	if provider == "codex" {
		if reasoning {
			before = `{"id":"rs_1","type":"reasoning","summary":[]},`
		}
		return fmt.Appendf(nil, `{"id":"resp_1","object":"response","created_at":1,"status":"completed","background":false,"error":null,"incomplete_details":null,"model":"gpt-5.4","output":[%s{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":%s}]}],"parallel_tool_calls":true,"previous_response_id":null,"reasoning":{"effort":"medium","summary":null},"store":false,"temperature":1.0,"text":{"format":{"type":"text"}},"tool_choice":"auto","tools":[],"top_p":1.0,"truncation":"disabled","usage":{"input_tokens":3,"output_tokens":9,"output_tokens_details":{"reasoning_tokens":7},"total_tokens":12},"user":null,"metadata":{}}`, before, answer)
	}
	if reasoning {
		before = `{"type":"thinking","thinking":"","signature":"c2ln"},`
	}
	return fmt.Appendf(nil, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[%s{"type":"text","text":%s}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":9}}`, before, answer)
}

func TestNextNativeReasoningAnswer(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, reasoning := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reasoning=%v", provider, reasoning), func(t *testing.T) {
				got, err := nativeAnswer(provider, nativeTestModel(provider), nativeReasoningReply(provider, "plain answer", reasoning), sessionTextLimit)
				if err != nil || got != "plain answer" {
					t.Fatalf("a complete answer was thrown away: got=%q err=%v", got, err)
				}
			})
		}
	}
}

func nativeOutcomeConfig(t *testing.T, provider, base string) Config {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	if err = os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	name := "AGENTS.md"
	if provider == "claude" {
		name = "CLAUDE.md"
	}
	file := filepath.Join(work, name)
	const text = "original instruction"
	if err = os.WriteFile(file, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	version, _ := nativeBuild(provider)
	return Config{Child: true, Model: nativeTestModel(provider), BaseURL: base + "/v1", Root: filepath.Join(root, "private"),
		Native: NativeConfig{Provider: provider, Version: version, Workspace: work, InstructionFile: file, Instructions: text}}
}

func nativeUpstream(t *testing.T, provider, mode string, posts *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "lost_response":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		case "canceled":
			<-r.Context().Done()
		case "truncated":
			w.Header().Set("Content-Length", "2000")
			fmt.Fprint(w, "{}")
		case "refused":
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error":"denied"}`)
		case "reasoning":
			w.Write(nativeReasoningReply(provider, "plain answer", true))
		default:
			w.Write(nativeReasoningReply(provider, "plain answer", false))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestNextNativeRepeatedClientRequest(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, repeat := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/repeat=%v", provider, repeat), func(t *testing.T) {
				var posts atomic.Int32
				cfg := nativeOutcomeConfig(t, provider, nativeUpstream(t, provider, "lost_response", &posts).URL)
				c, err := openStore(t.Context(), cfg, "node_readonly_v1")
				if err != nil {
					t.Fatal(err)
				}
				payload := completion{Model: cfg.Model, Messages: []message{{Role: "user", Content: []part{{Type: "text", Text: "work here"}}}}}
				prompt, err := nativePrompt(provider, payload)
				if err != nil {
					t.Fatal(err)
				}
				turn := &nativeExchange{client: c, ctx: t.Context(), dir: "/private/unit", prompt: prompt, capability: strings.Repeat("a", 64), limit: sessionTextLimit, payload: payload}
				bridge := httptest.NewUnstartedServer(turn)
				turn.addr = bridge.Listener.Addr().String()
				bridge.Start()
				defer bridge.Close()
				path := "/v1/responses"
				if provider == "claude" {
					path = "/v1/messages"
				}
				ask := func() int {
					req, _ := http.NewRequest(http.MethodPost, bridge.URL+path, bytes.NewReader(nativeAgentRequest(cfg, "/private/unit", prompt)))
					if provider == "claude" {
						req.Header.Set("X-Api-Key", turn.capability)
					} else {
						req.Header.Set("Authorization", "Bearer "+turn.capability)
					}
					res, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					res.Body.Close()
					return res.StatusCode
				}
				first := ask()
				second := 0
				if repeat {
					second = ask()
				}
				turn.mu.Lock()
				defer turn.mu.Unlock()
				if first != http.StatusBadRequest || repeat && second < 400 || posts.Load() != 1 || !errors.Is(turn.err, openlinker.ErrRuntimeStopUnconfirmed) {
					t.Fatalf("the uncertain model call was reported as an ordinary failure: statuses=%d,%d upstream=%d err=%v", first, second, posts.Load(), turn.err)
				}
			})
		}
	}
}

func TestNextNativeInstalledOutcome(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		exe := os.Getenv("OPENLINKER_TEST_NATIVE_" + strings.ToUpper(provider) + "_EXECUTABLE")
		t.Run(provider, func(t *testing.T) {
			for _, mode := range []string{"finished", "reasoning", "lost_response", "truncated", "refused", "canceled"} {
				t.Run(mode, func(t *testing.T) {
					if exe == "" {
						t.Skip("requires installed native provider and isolated loopback acceptance")
					}
					var posts atomic.Int32
					cfg := nativeOutcomeConfig(t, provider, nativeUpstream(t, provider, mode, &posts).URL)
					cfg.Native.Executable = exe
					c, err := Open(t.Context(), cfg, "node_readonly_v1")
					if err != nil {
						t.Fatalf("startup check: %v", err)
					}
					ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
					defer cancel()
					if mode == "canceled" {
						go func() {
							for posts.Load() == 0 && ctx.Err() == nil {
								time.Sleep(10 * time.Millisecond)
							}
							cancel()
						}()
					}
					r := nextRequest()
					r.Session, r.Child = nil, true
					start := time.Now()
					got, err := c.Execute(ctx, r)
					t.Logf("elapsed=%s upstream=%d got=%q err=%v", time.Since(start).Round(10*time.Millisecond), posts.Load(), got, err)
					uncertain := mode == "lost_response" || mode == "truncated" || mode == "canceled"
					answered := mode == "finished" || mode == "reasoning"
					if posts.Load() != 1 || answered != (err == nil && got == "plain answer") || uncertain != errors.Is(err, openlinker.ErrRuntimeStopUnconfirmed) {
						t.Fatalf("wrong outcome: upstream=%d got=%q err=%v", posts.Load(), got, err)
					}
				})
			}
		})
	}
}

func TestNextNativeReasoningBoundary(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		model := nativeTestModel(provider)
		good := string(nativeReasoningReply(provider, "plain answer", true))
		final, extra := `{"type":"text","text":"plain answer"}`, `{"type":"thinking","thinking":"later","signature":"c2ln"}`
		tool := `{"type":"tool_use","id":"t1","name":"forbidden","input":{}}`
		if provider == "codex" {
			final = good[strings.Index(good, `{"id":"msg_1"`):strings.Index(good, `],"parallel_tool_calls"`)]
			extra = `{"id":"rs_2","type":"reasoning","summary":[]}`
			tool = `{"type":"function_call","call_id":"t1","name":"forbidden","arguments":"{}"}`
		}
		if strings.Count(good, final) != 1 {
			t.Fatal("fixture has no single final answer")
		}
		accepted := map[string]string{
			"many":    strings.Replace(good, final, extra+","+final, 1),
			"dated":   strings.Replace(good, `"model":"`+model, `"model":"`+model+"-20260305", 1),
			"dashed":  strings.Replace(good, `"model":"`+model, `"model":"`+model+"-2026-03-05", 1),
			"unknown": strings.Replace(good, `"usage":`, `"future_field":{"value":1},"usage":`, 1),
		}
		if provider == "claude" {
			accepted["redacted"] = strings.Replace(good, final, `{"type":"redacted_thinking","data":"c2ln"},`+final, 1)
		}
		for name, raw := range accepted {
			if got, err := nativeAnswer(provider, model, []byte(raw), sessionTextLimit); err != nil || got != "plain answer" {
				t.Errorf("%s/%s lost a complete answer: %v", provider, name, err)
			}
		}
		for name, raw := range map[string]string{
			"only_reasoning": strings.Replace(good, ","+final, "", 1),
			"two_answers":    strings.Replace(good, final, final+","+final, 1),
			"tool":           strings.Replace(good, final, tool+","+final, 1),
			"tool_after":     strings.Replace(good, final, final+","+tool, 1),
			"not_object":     strings.Replace(good, final, "1,"+final, 1),
			"other_model":    strings.Replace(good, `"model":"`+model, `"model":"`+model+"-mini", 1),
			"bad_date":       strings.Replace(good, `"model":"`+model, `"model":"`+model+"-20261399", 1),
			"longer_date":    strings.Replace(good, `"model":"`+model, `"model":"`+model+"-20260305-x", 1),
		} {
			if raw == good {
				t.Fatalf("%s/%s fixture is unchanged", provider, name)
			}
			if got, err := nativeAnswer(provider, model, []byte(raw), sessionTextLimit); err == nil || got != "" {
				t.Errorf("%s/%s accepted", provider, name)
			}
		}
	}
}

func TestNextNativeAbandonedFolders(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", base)
	old := time.Now().Add(-2 * time.Hour)
	folder := func(name string, when time.Time) string {
		t.Helper()
		dir := filepath.Join(base, name)
		if os.MkdirAll(filepath.Join(dir, "isolated", "work"), 0700) != nil || os.WriteFile(filepath.Join(dir, "isolated", "work", "CLAUDE.md"), []byte("private"), 0600) != nil || os.Chtimes(dir, when, when) != nil {
			t.Fatal("fixture unavailable")
		}
		return dir
	}
	abandoned, recent, busy, other := folder("ol-v6-111", old), folder("ol-v6-222", time.Now()), folder("ol-v6-333", old), folder("ol-v6-other", old)
	target := folder("elsewhere", old)
	link := filepath.Join(base, "ol-v6-444")
	if os.Symlink(target, link) != nil {
		t.Fatal("fixture unavailable")
	}
	held, err := holdFolder(busy)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	sweepFolders()
	if _, err = os.Lstat(abandoned); !os.IsNotExist(err) {
		t.Error("abandoned instructions remain on disk")
	}
	for _, dir := range []string{recent, busy, other, target, link} {
		if _, err = os.Lstat(dir); err != nil {
			t.Errorf("removed %s", filepath.Base(dir))
		}
	}
	held.Close()
	sweepFolders()
	if _, err = os.Lstat(busy); !os.IsNotExist(err) {
		t.Error("released folder was not reclaimed")
	}
}
