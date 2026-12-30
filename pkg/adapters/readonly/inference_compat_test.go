package readonly

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNextReadonlyModelProbeEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		allowed    bool
	}{
		{"absent", `{"id":"isolated-test"}`, true},
		{"null", `{"id":"isolated-test","error": null }`, true},
		{"wrong_model", `{"id":"another","error":null}`, false},
		{"object", `{"id":"isolated-test","error":{"message":"private"}}`, false},
		{"false", `{"id":"isolated-test","error":false}`, false},
		{"list", `{"id":"isolated-test","error":[]}`, false},
		{"string", `{"id":"isolated-test","error":"private"}`, false},
		{"duplicate", `{"id":"isolated-test","error":{},"error":null}`, false},
		{"masked", `{"id":"isolated-test","Error":{},"error":null}`, false},
		{"truncated", `{"id":"isolated-test","error":nul`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/v1/models/isolated-test" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Error("unexpected model probe")
				}
				gets.Add(1)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			for _, channel := range []string{"node_readonly_v1", "plugin_readonly_v1"} {
				config := Config{Fresh: true, Child: true, BaseURL: server.URL + "/v1", Root: filepath.Join(t.TempDir(), "isolated"), Model: "isolated-test"}
				client, err := legacyModelFixture(t.Context(), config, channel)
				if tc.allowed && (err != nil || client == nil) || !tc.allowed && (err != errConfig || client != nil) {
					t.Errorf("unexpected result for %s: %v", channel, err)
				}
			}
			if gets.Load() != 2 {
				t.Fatalf("expected one GET per host, got %d", gets.Load())
			}
		})
	}
}

func nextReadonlyModelResponse(p *modelProbe, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reply = body
}

func TestNextReadonlyCompletionEnvelope(t *testing.T) {
	for _, channel := range []string{"node_readonly_v1", "plugin_readonly_v1"} {
		t.Run(channel, func(t *testing.T) {
			p, c := nextModel(t)
			client, err := legacyModelFixture(t.Context(), c, channel)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, outer, fields string
				allowed             bool
			}{
				{"absent", "", "", true},
				{"error_null", `,"error":null`, "", true},
				{"tool_null", "", `,"tool_calls":null`, true},
				{"tool_empty", "", `,"tool_calls":[ ]`, true},
				{"function_null", "", `,"function_call":null`, true},
				{"all_empty", `,"error":null`, `,"tool_calls":[],"function_call":null`, true},
				{"error_object", `,"error":{"detail":"private"}`, "", false},
				{"error_empty_list", `,"error":[]`, "", false},
				{"error_false", `,"error":false`, "", false},
				{"error_string", `,"error":""`, "", false},
				{"tool_call", "", `,"tool_calls":[{"name":"private"}]`, false},
				{"tool_empty_item", "", `,"tool_calls":[{}]`, false},
				{"tool_null_item", "", `,"tool_calls":[null]`, false},
				{"tool_wrong_object", "", `,"tool_calls":{}`, false},
				{"tool_wrong_string", "", `,"tool_calls":"[]"`, false},
				{"tool_wrong_flag", "", `,"tool_calls":false`, false},
				{"function_empty", "", `,"function_call":{}`, false},
				{"function_call", "", `,"function_call":{"name":"private"}`, false},
				{"function_list", "", `,"function_call":[]`, false},
				{"function_flag", "", `,"function_call":false`, false},
				{"duplicate_tool", "", `,"tool_calls":[{}],"tool_calls":[]`, false},
				{"masked_tool", "", `,"tool_calls":[{}],"Tool_Calls":[]`, false},
				{"masked_function", "", `,"function_call":{},"Function_Call":null`, false},
				{"masked_error", `,"error":{},"Error":null`, "", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					nextReadonlyModelResponse(p, fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":" answer\n"%s}}]%s}`, tc.fields, tc.outer))
					for _, child := range []bool{false, true} {
						r := nextRequest()
						if child {
							r.Session = nil
							r.Child = true
						}
						got, err := client.Execute(t.Context(), r)
						if tc.allowed && (err != nil || got != " answer\n") || !tc.allowed && (err != errModel || got != "") {
							t.Errorf("child=%t unexpected result: %v", child, err)
						}
					}
				})
			}
		})
	}
}

func TestNextReadonlyChildOutputLimit(t *testing.T) {
	for _, channel := range []string{"node_readonly_v1", "plugin_readonly_v1"} {
		t.Run(channel, func(t *testing.T) {
			p, c := nextModel(t)
			client, err := legacyModelFixture(t.Context(), c, channel)
			if err != nil {
				t.Fatal(err)
			}
			for _, child := range []bool{false, true} {
				r := nextRequest()
				if child {
					r.Session = nil
					r.Child = true
				}
				r.Input = map[string]any{"message": strings.Repeat("🙂", 4001)}
				before := len(p.calls())
				if got, err := client.Execute(t.Context(), r); got != "" || err != errRequest || len(p.calls()) != before {
					t.Fatal("oversized input reached model")
				}
				input := "  \n" + strings.Repeat("界", 3996) + " "
				r.Input = map[string]any{"message": input}
				for _, size := range []int{4000, 4001, 16000, 16001} {
					text := strings.Repeat("🙂", size)
					nextReadonlyModelResponse(p, fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"%s"}}]}`, text))
					got, err := client.Execute(t.Context(), r)
					allowed := size <= 4000 || child && size <= 16000
					if allowed && (err != nil || got != text) || !allowed && (err != errModel || got != "") {
						t.Errorf("child=%t output size %d: %v", child, size, err)
					}
				}
				if len(p.calls()) != before+4 {
					t.Fatal("unexpected model request count")
				}
				messages := []message{}
				if child {
					messages = append(messages, message{Role: "system", Content: "Return only plain text with at most 16000 Unicode characters."})
				}
				messages = append(messages, message{Role: "user", Content: []part{{Type: "text", Text: input}}})
				expected, err := json.Marshal(completion{Model: "isolated-test", Messages: messages})
				if err != nil {
					t.Fatal(err)
				}
				for _, raw := range p.calls()[before:] {
					if !bytes.Equal(raw, expected) {
						t.Errorf("child=%t incorrect message set, limit or user input", child)
						break
					}
				}
			}
		})
	}
}
