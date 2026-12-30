package agentnode

import (
	"context"
	"os"
	"strings"
	"testing"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func nextBoundNode(t *testing.T, h providertest.OriginalProfile) (*NativeAdapter, error) {
	t.Helper()
	env := nextNativeEnvironment(t, h.Provider, "0.180.0")
	for k, v := range h.Env {
		env[k] = v
	}
	prefix := "OPENLINKER_AGENT_NODE_" + strings.ToUpper(h.Provider)
	env[prefix+"_BIN"] = h.Bin
	env[prefix+"_MODEL"] = h.Model
	env[prefix+"_WORKSPACE"] = h.Workspace
	env[prefix+"_WEB_SEARCH"] = "false"
	env["OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT"] = "false"
	env["OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT"] = "false"
	if h.Mode == "dual" {
		env["OPENLINKER_AGENT_NODE_DELEGATION_TARGETS"] = nextTargets
	}
	n, err := NewFromEnvMap(env)
	if err != nil {
		return nil, err
	}
	if h.Provider == "codex" {
		a := n.Adapter.(*CodexAdapter)
		a.BaseURL = h.Base + "/v1"
		return a.native(), nil
	}
	a := n.Adapter.(*NativeAdapter)
	a.Config.ClaudeBaseURL = h.Base
	return a, nil
}

func TestNextNodeNativeOriginalProvider(t *testing.T) {
	providertest.OriginalProvider(t, func(t *testing.T, h providertest.OriginalProfile, ctx context.Context) (openlinker.RuntimeResult, error) {
		a, err := nextBoundNode(t, h)
		if err != nil {
			return openlinker.RuntimeResult{}, err
		}
		p, err := a.backend()
		if err != nil {
			return openlinker.RuntimeResult{}, err
		}
		return p.Run(ctx, agentexec.RunContext{RunID: "local-original", Input: "fixture work", PackageSnapshot: map[string]any{"schema_version": 1, "bundles": []any{}}})
	})
}

func TestNextNodeProtectedCredentials(t *testing.T) {
	for provider, key := range map[string]string{"codex": "CODEX_API_KEY", "claude": "ANTHROPIC_API_KEY"} {
		t.Run(provider, func(t *testing.T) {
			for _, invalid := range [][]string{nil, {"OTHER_KEY=local-synthetic"}, {key + "= "}, {key + "_FILE=/unknown"}, {key + "=first", key + "=other"}} {
				if ordinaryCredentialPresent(provider, invalid) {
					t.Error("ambiguous ordinary credentials")
				}
			}
			if !ordinaryCredentialPresent(provider, []string{key + "=local-synthetic"}) {
				t.Error("explicit original credential ignored")
			}
		})
	}
}

func TestNextNodeNativeEnrollment(t *testing.T) {
	providertest.OriginalEnrollment(t, func(t *testing.T, h providertest.OriginalProfile) ([]string, error) {
		a, err := nextBoundNode(t, h)
		if err != nil {
			return nil, err
		}
		err = a.Preflight(t.Context())
		if err != nil {
			return a.RuntimeFeatures(), err
		}
		features := a.RuntimeFeatures()
		if err := os.WriteFile(h.Env["OPENLINKER_AGENT_INSTRUCTION_FILE"], []byte("edited"), 0600); err != nil {
			t.Fatal(err)
		}
		if a.Preflight(t.Context()) == nil {
			t.Error("instruction edit did not stop enrollment")
		}
		if _, err := a.Run(t.Context(), "fixture work", RunContext{RunID: "local-original"}); err == nil {
			t.Error("edited source still in use")
		}
		return features, nil
	})
}
