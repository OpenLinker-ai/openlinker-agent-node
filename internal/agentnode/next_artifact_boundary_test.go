package agentnode

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestNextARTBridgeSealsOnlyCompleteReports(t *testing.T) {
	const source = "OPENLINKER_AGENT_ARTIFACT_TEXT_SOURCE"
	for _, mode := range []string{"http", "openclaw", "command"} {
		if _, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": mode, source: "both"}); err == nil {
			t.Errorf("%s advertised without source", mode)
		}
	}
	const good = `{"artifact_id":"x","artifact_type":"text","visibility":"shared","content":"ok"}`
	const event = `{"event_type":"run.artifact.delta","payload":{"artifact_id":"x","artifact_type":"text","visibility":"shared","append":false,"last_chunk":true,"text":""}}`
	for _, tc := range []struct {
		name, wire string
		broken     bool
	}{
		{"duplicate_envelope", `{"output":{},"output":{"artifacts":[` + good + `]}}`, true},
		{"duplicate_list", `{"output":{"artifacts":[],"artifacts":[` + good + `]}}`, true},
		{"trailing", `{"output":{"artifacts":[` + good + `]}}{}`, true},
		{"truncated_http", `{"output":{"artifacts":[` + good + `]}}`, true},
		{"empty_reset", `{"output":{"summary":"ok"},"events":[` + event + `]}`, false},
		{"explicit_failure", `{"status":"failed","output":{"artifacts":[` + good + `]}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "truncated_http" {
					w.Header().Set("Content-Length", "2048")
				}
				fmt.Fprint(w, tc.wire)
			}))
			defer svc.Close()
			node, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": "http", "OPENLINKER_AGENT_NODE_HTTP_URL": svc.URL, source: "both"})
			if err != nil {
				t.Fatal(err)
			}
			node.Helper = nil
			result, err := (runtimeAdapterHandler{node: node}).Handle(t.Context(), openlinker.RuntimeContext{RunID: "r"})
			if tc.broken {
				if err == nil && result.Status == "success" {
					t.Fatal("accepted ambiguous response")
				}
				return
			}
			if err != nil || len(result.Events) != 1 {
				t.Fatal("reset lost")
			}
			v := result.Events[0].Payload.(map[string]any)
			if v["append"] != false || v["last_chunk"] != true || v["text"] != "" {
				t.Fatal("empty tail changed")
			}
		})
	}
	for i, raw := range []string{
		strings.Replace(good, `"x"`, `"default"`, 1),
		strings.Replace(good, `"x"`, `" x"`, 1),
		strings.Replace(good, `"x"`, `""`, 1),
		strings.Replace(good, `"x"`, `"`+strings.Repeat("界", 201)+`"`, 1),
		strings.Replace(good, `"x"`, `"\udfff"`, 1),
		strings.Replace(good, `"content":"ok"`, `"content":"first","content":"next"`, 1),
		strings.Replace(good, `"artifact_type":"text",`, "", 1),
	} {
		svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"output":{"artifacts":[`+raw+`,`+good+`]}}`)
		}))
		node, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": "http", "OPENLINKER_AGENT_NODE_HTTP_URL": svc.URL, source: "final_only"})
		if err != nil {
			t.Fatal(err)
		}
		node.Helper = nil
		result, err := (runtimeAdapterHandler{node: node}).Handle(t.Context(), openlinker.RuntimeContext{RunID: "r"})
		svc.Close()
		if err != nil || result.Status != "success" {
			t.Fatal("one questionable item rejected the whole run")
		}
		output, ok := result.Output.(map[string]any)
		if !ok {
			t.Fatal("unexpected output shape")
		}
		items := output["artifacts"].([]any)
		if items[0].(map[string]any)["visibility"] == "shared" || items[1].(map[string]any)["visibility"] != "shared" {
			t.Errorf("wrong stable-id policy %d", i)
		}
	}
}
