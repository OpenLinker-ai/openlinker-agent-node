package agentnode

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const invitedCallerSwitch = "OPENLINKER_AGENT_NODE_ACCEPT_INVITED_CALLERS"
const invitedCallerFeature = "collab_callers.v1"

func checkInvitedCallerFeatures(t *testing.T, env Env, want []string) {
	t.Helper()
	node, err := NewFromEnvMap(env)
	if err != nil {
		t.Fatal(err)
	}
	adapter, ok := node.Adapter.(interface{ RuntimeFeatures() []string })
	if !ok {
		t.Fatalf("%T does not report Runtime features", node.Adapter)
	}
	enabled := slices.Contains(want, invitedCallerFeature)
	env[invitedCallerSwitch] = "do-not-reload"
	features := adapter.RuntimeFeatures()
	if !slices.Equal(features, want) {
		t.Fatalf("%T features = %v, want %v", node.Adapter, features, want)
	}
	if len(features) != 0 {
		features[0] = "changed-by-consumer"
	}
	report, err := json.Marshal(node.ConfigurationReport())
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Accept *bool `json:"accept_invited_callers"`
	}
	if json.Unmarshal(report, &policy) != nil || policy.Accept == nil || *policy.Accept != enabled || !slices.Equal(adapter.RuntimeFeatures(), want) {
		t.Fatalf("inconsistent or mutable feature policy: %s, %v", report, adapter.RuntimeFeatures())
	}
}

func TestInvitedCallersBridgeFeatures(t *testing.T) {
	for _, mode := range []string{"http", "openclaw", "command", "a2a"} {
		t.Run(mode, func(t *testing.T) {
			checkInvitedCallerFeatures(t, Env{"OPENLINKER_AGENT_NODE_ADAPTER": mode}, nil)
			checkInvitedCallerFeatures(t, Env{"OPENLINKER_AGENT_NODE_ADAPTER": mode, invitedCallerSwitch: "off"}, nil)
			checkInvitedCallerFeatures(t, Env{"OPENLINKER_AGENT_NODE_ADAPTER": mode, invitedCallerSwitch: " YES "}, []string{invitedCallerFeature})
		})
	}
	for _, variable := range []string{"HTTP_URL", "COMMAND", "A2A_BASE_URL"} {
		checkInvitedCallerFeatures(t, Env{"OPENLINKER_AGENT_NODE_" + variable: "target", invitedCallerSwitch: "true"}, []string{invitedCallerFeature})
	}
}

func TestInvitedCallersNativeFeatures(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		base := []string{"skill_packages.v1", "skill_packages." + provider + ".v1", "mcp_bindings.v1", "delegated_run_read.v1"}
		t.Run(provider+"/off", func(t *testing.T) {
			checkInvitedCallerFeatures(t, Env{"OPENLINKER_AGENT_NODE_ADAPTER": provider, "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off"}, base)
		})
		for _, mode := range []string{"", "native"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				env := defaultIsolationEnv(t, provider)
				env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = mode
				isolated := append(slices.Clone(base), "session_isolation.v1")
				checkInvitedCallerFeatures(t, env, isolated)
				env[invitedCallerSwitch] = "on"
				if provider == "claude" {
					env["OPENLINKER_AGENT_NODE_CODEX_MOCK_RESPONSE"] = "ignored"
				}
				checkInvitedCallerFeatures(t, env, append(slices.Clone(isolated), invitedCallerFeature))
			})
		}
	}
	checkInvitedCallerFeatures(t, Env{"OPENLINKER_AGENT_NODE_ADAPTER": "codex", "OPENLINKER_AGENT_NODE_CODEX_MOCK_RESPONSE": "mock"}, nil)
}

func TestInvitedCallersRejectUnsafeConfiguration(t *testing.T) {
	for _, mode := range []string{"http", "openclaw", "command", "a2a", "codex", "claude"} {
		env := Env{"OPENLINKER_AGENT_NODE_ADAPTER": mode, invitedCallerSwitch: "secret-typo", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off"}
		node, err := NewFromEnvMap(env)
		if node != nil || err == nil || !strings.Contains(err.Error(), invitedCallerSwitch) || strings.Contains(err.Error(), "secret-typo") {
			t.Errorf("%s invalid switch accepted or leaked: %v", mode, err)
		}
		if mode == "codex" || mode == "claude" {
			env[invitedCallerSwitch] = "true"
			node, err = NewFromEnvMap(env)
			if node != nil || err == nil || !strings.Contains(err.Error(), invitedCallerSwitch) || !strings.Contains(err.Error(), "SESSION_ISOLATION=native") {
				t.Errorf("%s accepted callers without native isolation: %v", mode, err)
			}
		}
	}
	for _, mode := range []string{"", "off", "native"} {
		env := Env{"OPENLINKER_AGENT_NODE_ADAPTER": "codex", invitedCallerSwitch: "1", "OPENLINKER_AGENT_NODE_CODEX_MOCK_RESPONSE": "secret-mock", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": mode}
		if node, err := NewFromEnvMap(env); node != nil || err == nil || strings.Contains(err.Error(), "secret-mock") {
			t.Errorf("mock enabled for invited callers with isolation %q: %v", mode, err)
		}
	}
}

func TestInvitedCallersNativeAuthority(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			env := defaultIsolationEnv(t, provider)
			env[invitedCallerSwitch] = "true"
			env["OPENLINKER_AGENT_NODE_"+strings.ToUpper(provider)+"_BIN"] = filepath.Join(t.TempDir(), "must-not-run")
			node, err := NewFromEnvMap(env)
			if err != nil {
				t.Fatal(err)
			}
			handler := runtimeAdapterHandler{node: node}
			for _, tc := range []struct {
				authority *openlinker.RuntimeAuthorityContext
				source    string
				runID     string
			}{
				{nil, "core", "current"},
				{&openlinker.RuntimeAuthorityContext{PrincipalScopeID: " "}, "core", "current"},
				{&openlinker.RuntimeAuthorityContext{PrincipalScopeID: "trusted"}, "caller", "current"},
				{&openlinker.RuntimeAuthorityContext{PrincipalScopeID: "trusted"}, "core", "other"},
			} {
				result, err := handler.Handle(context.Background(), openlinker.RuntimeContext{
					AgentID: "agent", RunID: "current", Authority: tc.authority,
					Input: map[string]any{"principal_scope_id": "spoofed", "accept_invited_callers": true},
					Metadata: openlinker.RuntimeJSONMap{"conversation": map[string]any{
						"source": tc.source, "current_run_id": tc.runID, "session_key": "same",
					}},
				})
				if err != nil || result.Status != "failed" || result.Error == nil || !strings.Contains(result.Error.Message, "trusted Core") {
					t.Fatalf("untrusted session did not fail before execution: %+v, %v", result.Error, err)
				}
			}
		})
	}
}

func TestInvitedCallersRequireIsolationAtStartup(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			env := defaultIsolationEnv(t, provider)
			env[invitedCallerSwitch] = "true"
			prefix := "OPENLINKER_AGENT_NODE_" + strings.ToUpper(provider)
			env[prefix+"_BIN"] = filepath.Join(t.TempDir(), "must-not-run")
			env[prefix+"_WORKSPACE"] = "secret-workspace"
			if node, err := NewFromEnvMap(env); node != nil || err == nil || strings.Contains(err.Error(), "SESSION_ISOLATION=off") || strings.Contains(err.Error(), "secret-workspace") {
				t.Fatalf("unsafe advice or workspace accepted: %v", err)
			}
			delete(env, prefix+"_WORKSPACE")
			for _, change := range []string{"off", "mock"} {
				if provider != "codex" && change == "mock" {
					continue
				}
				node, err := NewFromEnvMap(env)
				if err != nil {
					t.Fatal(err)
				}
				switch adapter := node.Adapter.(type) {
				case *CodexAdapter:
					if change == "mock" {
						adapter.MockResponse = "mock"
					} else {
						adapter.SessionIsolation.Mode = "off"
					}
				case *NativeAdapter:
					adapter.Config.SessionIsolation.Mode = "off"
				}
				if err := node.Start(t.Context()); err == nil || !strings.Contains(err.Error(), invitedCallerSwitch) || node.worker != nil {
					t.Fatalf("changed %s policy reached provider or Worker: %v", change, err)
				}
			}
		})
	}
}
