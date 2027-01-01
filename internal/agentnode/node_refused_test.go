package agentnode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type registeredTestAdapter struct {
	*shutdownTestAdapter
	features []string
}

func (adapter registeredTestAdapter) RuntimeFeatures() []string { return adapter.features }

func startRefusedNode(t *testing.T, status int, code string, features []string) error {
	t.Helper()
	core := newShutdownTestCore(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == shutdownTestRuntimePath+"/sessions" {
			writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": "refused by the test"}})
			return
		}
		core.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	node := newShutdownTestNode(t, core, registeredTestAdapter{newShutdownTestAdapter(), features}, &shutdownTestLog{})
	node.OpenLinkerURL = server.URL
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err := node.Start(ctx)
	if err == nil || !strings.Contains(err.Error(), code) {
		t.Fatalf("refusal lost its cause: %v", err)
	}
	return err
}

func TestNodeExplainsARefusedRegistration(t *testing.T) {
	for _, features := range [][]string{{"session_isolation.v1", "mcp_bindings.v1"}, {"mcp_bindings.v1"}, nil} {
		text := startRefusedNode(t, http.StatusUpgradeRequired, "RUNTIME_CLIENT_UPGRADE_REQUIRED", features).Error()
		for _, want := range append(append([]string{AgentNodeVersion, "registered", "docs/controlled-upgrade.md"}, openlinker.RuntimeRequiredFeatures()...), features...) {
			if !strings.Contains(text, want) {
				t.Fatalf("missing %q in %q", want, text)
			}
		}
		if isolated := slices.Contains(features, "session_isolation.v1"); strings.Contains(text, "session_isolation.v1") != isolated {
			t.Fatalf("isolated=%v: %q", isolated, text)
		}
	}
}

func TestNodeKeepsOtherRefusalsUnchanged(t *testing.T) {
	if text := startRefusedNode(t, http.StatusForbidden, "PERMISSION_DENIED", nil).Error(); strings.Contains(text, "controlled-upgrade") {
		t.Fatalf("unrelated refusal explained as an upgrade: %q", text)
	}
}

func TestRegistrationMismatchIsRecognizedOnEveryTransport(t *testing.T) {
	for text, want := range map[string]bool{
		"RUNTIME_CLIENT_UPGRADE_REQUIRED (HTTP 426)":                        true,
		"websocket: close 4406":                                             true,
		"websocket: close 4406: RUNTIME_CLIENT_UPGRADE_REQUIRED":            true,
		"websocket: close 4401: UNAUTHORIZED":                               false,
		"RUNTIME_REQUIRED_FEATURE_MISSING (HTTP 426)":                       false,
		"dial tcp 127.0.0.1:4406: connect: connection refused":              false,
		"openlinker: runtime worker shut down before the session was ready": false,
	} {
		if registrationMismatch(text) != want {
			t.Errorf("%q: want %v", text, want)
		}
	}
}

func TestConfigurationReportListsRegisteredFeatures(t *testing.T) {
	required := openlinker.RuntimeRequiredFeatures()
	for _, provider := range []string{"codex", "claude", "acp"} {
		env := defaultIsolationEnv(t, provider)
		for _, isolated := range []bool{true, false} {
			if !isolated {
				env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = "off"
			}
			node, err := NewFromEnvMap(env)
			if err != nil {
				t.Fatal(err)
			}
			want := append(required, node.Adapter.(interface{ RuntimeFeatures() []string }).RuntimeFeatures()...)
			slices.Sort(want)
			got := node.ConfigurationReport().RuntimeFeatures
			if !slices.Equal(got, want) || slices.Contains(got, "session_isolation.v1") != isolated {
				t.Fatalf("%s isolated=%v: got %v want %v", provider, isolated, got, want)
			}
		}
	}
	node, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": "http"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(required)
	if got := node.ConfigurationReport().RuntimeFeatures; !slices.Equal(got, required) {
		t.Fatalf("http adapter reports %v, want %v", got, required)
	}
}
