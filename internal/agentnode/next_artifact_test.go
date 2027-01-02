package agentnode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNextARTBridgeRejectsAmbiguousHelperEvent(t *testing.T) {
	node, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": "http", "OPENLINKER_AGENT_NODE_HTTP_URL": "http://127.0.0.1:1", "OPENLINKER_AGENT_ARTIFACT_TEXT_SOURCE": "both"})
	if err != nil {
		t.Fatal(err)
	}
	server := node.Helper
	if err := server.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer server.Stop(context.Background())
	var accepted int
	session := server.CreateSession("current", &RunContext{Emit: func(kind string, payload any) { accepted++ }})
	defer session.Close()
	for i, payload := range []string{`{"artifact_id":"a","artifact_type":"text","visibility":"shared","text":"wrong","text":"forged"}`, `{"artifact_id":"a","artifact_type":"text","visibility":"shared","text":"\ud800"}`, `{"artifact_id":"a","artifact_type":"text","visibility":"shared","text":"ok","last_chunk":true}`} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, session.Info.Endpoints.Events, strings.NewReader(`{"event_type":"run.artifact.delta","payload":`+payload+`}`))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range session.Info.Headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if (res.StatusCode/100 == 2) != (i == 2) {
			t.Errorf("event %d returned %d", i, res.StatusCode)
		}
	}
	if accepted != 1 {
		t.Fatalf("published %d ambiguous events", accepted)
	}
}

func TestNextARTDoesNotRewriteLegacyEnvelope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"events":[{"event_type":"run.artifact.delta","payload":{"text":"ignore"}}],"output":{"artifacts":[{"content":{"text":"original"}}]}}`)
	}))
	defer server.Close()
	node, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": "http", "OPENLINKER_AGENT_NODE_HTTP_URL": server.URL})
	if err != nil {
		t.Fatal(err)
	}
	got, err := node.Adapter.Run(t.Context(), map[string]any{"artifact_text": "both"}, RunContext{})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(got)
	if string(body) != `{"artifacts":[{"content":{"text":"original"}}]}` {
		t.Fatal("changed default response")
	}
}
