package agentnode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const nextTargets = `["22222222-2222-4222-8222-222222222222","33333333-3333-4333-8333-333333333333"]`

func nextNativeEnvironment(t *testing.T, provider, version string) Env {
	t.Helper()
	if provider == "codex" {
		version = "codex-cli " + version
	} else {
		version += " (Claude Code)"
	}
	t.Setenv("ANTHROPIC_API_KEY", "local-synthetic")
	bin := writeFakeCodex(t, "#!/bin/sh\ncase \"$*\" in\n--version) echo '"+version+"';;\n'--help'|'app-server --help') echo 'app-server generate-json-schema --listen --config --disable --restricted --settings --permission-prompts --tools --safe-mode --bare --no-chrome --disable-slash-commands --permission-mode --resume stream-json --verbose --include-partial-messages --strict-mcp-config';;\n'plugin capabilities') echo '{\"protocol\":\"openlinker.agent-host.v1\",\"delegation_proxy\":true}';;\n*) exit 99;;\nesac\n")
	return Env{
		"OPENLINKER_AGENT_NODE_ADAPTER":                               provider,
		"OPENLINKER_AGENT_NODE_SESSION_ISOLATION":                     "off",
		"OPENLINKER_AGENT_NODE_" + strings.ToUpper(provider) + "_BIN": bin,
		"OPENLINKER_AGENT_NODE_DELEGATION_PROXY_BIN":                  bin,
	}
}

func TestNextNodeEnrollment(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, mode := range []string{"off", "dual", "parent", "session", "files", "child", "old", "mock", "no-target", "no-store", "files-no-session", "bad-model", "typo"} {
			if provider == "claude" && mode == "mock" {
				continue
			}
			t.Run(provider+"-"+mode, func(t *testing.T) {
				var probes atomic.Int32
				endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "GET" || r.URL.Path != "/v1/models/isolated-test" {
						t.Error("invalid inference preflight")
					}
					probes.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if mode == "bad-model" {
						fmt.Fprint(w, `{"id":"wrong"}`)
						return
					}
					fmt.Fprint(w, `{"id":"isolated-test"}`)
				}))
				defer endpoint.Close()
				version := map[string]string{"codex": "0.180.0", "claude": "2.1.358"}[provider]
				if mode == "old" {
					version = map[string]string{"codex": "0.153.0", "claude": "2.1.259"}[provider]
				}
				env := nextNativeEnvironment(t, provider, version)
				env["OPENLINKER_AGENT_READONLY_BASE_URL"] = endpoint.URL + "/v1"
				env["OPENLINKER_AGENT_READONLY_MODEL"] = "isolated-test"
				env["OPENLINKER_AGENT_READONLY_ROOT"] = filepath.Join(t.TempDir(), "private-readonly")
				switch mode {
				case "dual":
					env["OPENLINKER_AGENT_DELEGATION_BATCH"] = "true"
					env["OPENLINKER_AGENT_DELEGATION_READONLY"] = "true"
					env["OPENLINKER_AGENT_NODE_DELEGATION_TARGETS"] = nextTargets
				case "parent", "old", "mock", "no-target", "typo":
					env["OPENLINKER_AGENT_DELEGATION_BATCH"] = "true"
					env["OPENLINKER_AGENT_NODE_DELEGATION_TARGETS"] = nextTargets
					if mode == "mock" {
						env["OPENLINKER_AGENT_NODE_CODEX_MOCK_RESPONSE"] = "no"
					}
					if mode == "no-target" {
						delete(env, "OPENLINKER_AGENT_NODE_DELEGATION_TARGETS")
					}
					if mode == "typo" {
						env["OPENLINKER_AGENT_DELEGATION_BATCH"] = "do-not-print"
					}
				case "session", "files", "no-store", "bad-model":
					env["OPENLINKER_AGENT_FRESH_SESSIONS"] = "true"
					if mode == "files" {
						env["OPENLINKER_AGENT_PROPOSAL_FILES"] = "true"
					}
					if mode == "no-store" {
						delete(env, "OPENLINKER_AGENT_READONLY_ROOT")
					}
				case "files-no-session":
					env["OPENLINKER_AGENT_PROPOSAL_FILES"] = "true"
				case "child":
					env["OPENLINKER_AGENT_DELEGATION_READONLY"] = "true"
				}
				n, err := NewFromEnvMap(env)
				if err == nil {
					report, _ := json.Marshal(n.ConfigurationReport())
					if strings.Contains(string(report), "isolated-test") || strings.Contains(string(report), endpoint.URL) {
						t.Error("sensitive preflight report")
					}
					if f := n.Adapter.(interface{ RuntimeFeatures() []string }).RuntimeFeatures(); slices.Contains(f, "delegation_batch.v1") || slices.Contains(f, "fresh_session.v1") {
						t.Error("claimed support before preflight")
					}
					err = n.Adapter.(interface{ Preflight(context.Context) error }).Preflight(t.Context())
				}
				want := slices.Contains([]string{"off", "dual", "parent", "session", "files", "child"}, mode)
				if (err == nil) != want {
					t.Fatalf("preflight mode %s: %v", mode, err)
				}
				if err != nil {
					if strings.Contains(err.Error(), "do-not-print") {
						t.Error("reflected bad option")
					}
					return
				}
				features := n.Adapter.(interface{ RuntimeFeatures() []string }).RuntimeFeatures()
				for feature, enabled := range map[string]bool{"delegation_parent.v1": mode == "dual", "delegation_batch.v1": mode == "parent" || mode == "child" || mode == "dual", "delegation_join_pending.v1": mode == "parent" || mode == "child" || mode == "dual", "delegation_readonly.v1": mode == "child" || mode == "dual", "fresh_session.v1": mode == "session" || mode == "files", "readonly_input.v1": mode == "files", "delegated_run_read.v1": true} {
					if slices.Contains(features, feature) != enabled {
						t.Errorf("wrong %s readiness %v", feature, features)
					}
				}
				if (probes.Load() == 1) != (mode == "dual" || mode == "child" || mode == "files" || mode == "session") {
					t.Errorf("probes %d", probes.Load())
				}
			})
		}
	}
}

func TestNextNodeRefusesUnisolatedBridges(t *testing.T) {
	for _, mode := range []string{"command", "http", "openclaw", "a2a"} {
		for _, key := range []string{"OPENLINKER_AGENT_DELEGATION_BATCH", "OPENLINKER_AGENT_FRESH_SESSIONS", "OPENLINKER_AGENT_PROPOSAL_FILES", "OPENLINKER_AGENT_DELEGATION_READONLY"} {
			if _, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": mode, key: "true"}); err == nil {
				t.Errorf("accepted %s on %s", key, mode)
			}
		}
	}
}

func TestNextARTSourceAndRawEnvelope(t *testing.T) {
	const source = "OPENLINKER_AGENT_ARTIFACT_TEXT_SOURCE"
	const response = `{"output":{"summary":"unchanged","artifacts":[{"artifact_id":"a","artifact_type":"text","visibility":"shared","content":{"text":" line\n "}},{"artifact_id":"b","artifact_type":"text","visibility":"shared","content":{"text":"secret","text":"bad"}},{"artifact_type":"text","visibility":"shared","content":"no id"},{"artifact_id":"d","artifact_type":"text","visibility":"private","content":"private"}]},"events":[{"event_type":"run.artifact.delta","payload":{"artifact_id":"a","artifact_type":"text","visibility":"shared","append":false,"last_chunk":true,"text":" line\n "}}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, response) }))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "backend")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat >/dev/null\nprintf '%s' '"+response+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"command", "http", "openclaw"} {
		for _, policy := range []string{"", "final_only", "stream_only", "both", "unknown", "both,stream_only"} {
			t.Run(mode+"-"+policy, func(t *testing.T) {
				n, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": mode, "OPENLINKER_AGENT_NODE_HTTP_URL": server.URL, "OPENLINKER_AGENT_NODE_COMMAND": path, source: policy})
				if invalid := policy == "unknown" || strings.Contains(policy, ","); invalid != (err != nil) {
					t.Fatalf("source: %v", err)
				}
				if err != nil {
					return
				}
				f := n.Adapter.(interface{ RuntimeFeatures() []string }).RuntimeFeatures()
				if policy == "" {
					if len(f) != 0 {
						t.Fatal("old bridge enrolled")
					}
					return
				}
				if !slices.Equal(f, []string{"artifact_text." + policy + ".v1"}) {
					t.Errorf("features %v", f)
				}
				n.Helper = nil
				got, err := (runtimeAdapterHandler{node: n}).Handle(t.Context(), openlinker.RuntimeContext{RunID: "run", Input: map[string]any{"source": "spoof"}})
				if err != nil || got.Status != "success" {
					t.Fatalf("unrelated artifact failed run: %v, %v", got.Error, err)
				}
				body, _ := json.Marshal(got.Output)
				var result struct {
					Summary   string
					Artifacts []struct {
						ArtifactID string `json:"artifact_id"`
						Visibility string
						Content    any
					}
				}
				if json.Unmarshal(body, &result) != nil || result.Summary != "unchanged" || len(result.Artifacts) != 4 {
					t.Fatal("artifact envelope lost")
				}
				if result.Artifacts[0].ArtifactID != "a" || result.Artifacts[0].Visibility != "shared" || result.Artifacts[0].Content.(map[string]any)["text"] != " line\n " {
					t.Fatal("changed approved text")
				}
				for _, a := range result.Artifacts[1:] {
					if a.Visibility == "shared" {
						t.Error("malformed or private item declared shared")
					}
				}
				if len(got.Events) != 1 || got.Events[0].EventType != "run.artifact.delta" || got.Events[0].Payload.(map[string]any)["text"] != " line\n " {
					t.Error("stream order or bytes lost")
				}
			})
		}
	}
	for _, mode := range []string{"a2a", "codex", "claude"} {
		if _, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": mode, "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off", source: "final_only"}); err == nil {
			t.Error("unsupported artifact source", mode)
		}
	}
}
