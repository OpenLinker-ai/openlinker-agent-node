package agentnode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestInvitedCallersSeparatePrincipals(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			bin := filepath.Join(t.TempDir(), provider)
			build := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", bin, "../../pkg/adapters/testdata/session-client")
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build session peer: %v %s", err, out)
			}
			var baseline string
			for _, enabled := range []bool{false, true} {
				env := defaultIsolationEnv(t, provider)
				env["OPENLINKER_AGENT_NODE_"+strings.ToUpper(provider)+"_BIN"] = bin
				env[invitedCallerSwitch] = strconv.FormatBool(enabled)
				node, err := NewFromEnvMap(env)
				if err != nil {
					t.Fatal(err)
				}
				processEnv := []string{"HOME=" + env["HOME"], "PATH=" + os.Getenv("PATH")}
				switch adapter := node.Adapter.(type) {
				case *CodexAdapter:
					adapter.Env = processEnv
				case *NativeAdapter:
					adapter.Config.Env = processEnv
				}
				handler := runtimeAdapterHandler{node: node}
				type receipt struct {
					Workspace, ID, Previous, Prompt string
				}
				invoke := func(runID, principal, memory string) receipt {
					t.Helper()
					spec, _ := json.Marshal(JSONMap{"Memory": memory, "IncludePrompt": true})
					result, err := handler.Handle(ctx, openlinker.RuntimeContext{
						AgentID: "agent", RunID: runID,
						Authority: &openlinker.RuntimeAuthorityContext{PrincipalScopeID: principal},
						Input:     map[string]any{"text": "fixture_spec=" + base64.StdEncoding.EncodeToString(spec), "principal_scope_id": "same-untrusted-input"},
						Metadata: openlinker.RuntimeJSONMap{"conversation": map[string]any{
							"source": "core", "session_key": "shared-key", "current_run_id": runID,
						}},
					})
					output := jsonMapFromAny(result.Output)
					if err != nil || result.Status != "success" || output["session_isolation"] != "native" {
						t.Fatalf("native execution failed: %v %+v", err, result.Error)
					}
					var r receipt
					summary, _ := output["summary"].(string)
					if json.Unmarshal([]byte(summary), &r) != nil || r.ID == "" || r.Workspace == "" || !strings.Contains(r.Prompt, "same-untrusted-input") {
						t.Fatal("incomplete native execution evidence")
					}
					return r
				}
				first := invoke("run-1", "owner", "private-owner")
				if !enabled {
					baseline = first.Prompt
					continue
				}
				if first.Prompt != baseline {
					t.Fatal("collaboration changed the provider prompt")
				}
				other := invoke("run-2", "invited", "private-invited")
				back := invoke("run-3", "owner", "")
				if other.Workspace == first.Workspace || other.ID == first.ID || other.Previous != "" ||
					back.Workspace != first.Workspace || back.ID != first.ID || back.Previous != "private-owner" {
					t.Fatal("native workspace or history crossed trusted principal scopes")
				}
			}
		})
	}
}
