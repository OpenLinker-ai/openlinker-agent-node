package agentnode

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
)

func TestNextProductionHost(t *testing.T) {
	providertest.NextHost(t, func(ctx context.Context, h providertest.NextHostConfig, env map[string]string) error {
		env["OPENLINKER_AGENT_NODE_ADAPTER"] = h.Provider
		if h.Role == "artifact" {
			env["OPENLINKER_AGENT_NODE_HTTP_URL"] = h.ProviderURL + "/run"
		}
		env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = "off"
		env["OPENLINKER_AGENT_NODE_DATA_DIR"] = t.TempDir()
		env["OPENLINKER_AGENT_NODE_TRANSPORT"] = h.Mode
		env["OPENLINKER_AGENT_NODE_DELEGATION_PROXY_BIN"] = h.Proxy
		env["OPENLINKER_AGENT_NODE_HEARTBEAT_SECONDS"] = "1"
		env["OPENLINKER_AGENT_NODE_CLAIM_WAIT_SECONDS"] = "1"
		env["OPENLINKER_AGENT_NODE_COMMAND_WAIT_SECONDS"] = "1"
		env["OPENLINKER_AGENT_NODE_TIMEOUT_MS"] = "80000"
		prefix := "OPENLINKER_AGENT_NODE_" + strings.ToUpper(h.Provider)
		env[prefix+"_BIN"] = h.Bin
		env[prefix+"_MODEL"] = h.Model
		env[prefix+"_WORKSPACE"] = h.Workspace
		env[prefix+"_WEB_SEARCH"] = "false"
		if h.Role == "session" || h.Role == "child" {
			t.Setenv("CODEX_API_KEY", env["CODEX_API_KEY"])
			t.Setenv("ANTHROPIC_API_KEY", env["ANTHROPIC_API_KEY"])
			t.Setenv("ANTHROPIC_API_KEY_FILE", "")
			env["OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT"] = "false"
			env["OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT"] = "false"
		}
		if len(h.Targets) != 0 {
			raw, _ := json.Marshal(h.Targets)
			env["OPENLINKER_AGENT_NODE_DELEGATION_TARGETS"] = string(raw)
		}
		n, err := NewFromEnvMap(env)
		if err != nil {
			return err
		}
		n.Logger = log.New(io.Discard, "", 0)
		if h.Provider == "codex" {
			n.Adapter.(*CodexAdapter).BaseURL = h.ModelBase
		}
		if h.Provider == "claude" && (h.Role == "session" || h.Role == "child") {
			n.Adapter.(*NativeAdapter).Config.ClaudeBaseURL = h.ProviderURL
		}
		return n.Start(ctx)
	})
}
