package providertest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNextNativeAgentFixturesRejectLegacyServices(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			file, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("OPENLINKER_TEST_NATIVE_"+strings.ToUpper(provider)+"_EXECUTABLE", file)
			exe, model, workspace := NativeAgent(t, provider)
			name := "AGENTS.md"
			expected := "gpt-5.4"
			if provider == "claude" {
				name, expected = "CLAUDE.md", "claude-sonnet-4-6"
			}
			body, err := os.ReadFile(filepath.Join(workspace, name))
			if err != nil || string(body) != "VERIFIED_ORIGINAL_"+strings.ToUpper(provider)+"_INSTRUCTIONS_6" ||
				exe != file || model != expected || os.Getenv("OPENLINKER_AGENT_INSTRUCTION_FILE") != filepath.Join(workspace, name) ||
				os.Getenv("OPENLINKER_SKILL_PACKAGES_DISABLED") != "true" {
				t.Fatal("invalid isolated test workspace")
			}
			h := NextHostConfig{Provider: provider, ProviderURL: "http://127.0.0.1:12335", Role: "session", EvidenceDir: filepath.Join(t.TempDir(), "proof")}
			config := map[string]string{}
			prepareNativeHost(t, &h, config)
			if info, err := os.Stat(h.Proxy); err != nil || !filepath.IsAbs(h.Proxy) || !info.Mode().IsRegular() || info.Mode()&0100 == 0 {
				t.Fatal("missing synthetic host proxy")
			}
			if h.Bin != file || h.Model != model || h.ModelBase != h.ProviderURL+"/v1" || config["OPENLINKER_AGENT_READONLY_MODEL"] != model ||
				config["OPENLINKER_AGENT_READONLY_ROOT"] != h.EvidenceDir || config["OPENLINKER_AGENT_INSTRUCTION_FILE"] != filepath.Join(h.Workspace, name) ||
				config["OPENLINKER_AGENT_SKILL_PACKAGES_DISABLED"] != "" || config["OPENLINKER_SKILL_PACKAGES_DISABLED"] != "true" ||
				config["OPENLINKER_AGENT_FRESH_SESSIONS"] != "true" || config["OPENLINKER_AGENT_PROPOSAL_FILES"] != "true" || config["OPENLINKER_AGENT_DELEGATION_READONLY"] != "" {
				t.Fatal("native host did not use original deployment")
			}
			if provider == "claude" && config["OPENLINKER_AGENT_CLAUDE_BASE_URL"] != h.ProviderURL {
				t.Fatal("Claude target was replaced")
			}
			h.Role = "child"
			config = map[string]string{}
			prepareNativeHost(t, &h, config)
			if config["OPENLINKER_AGENT_DELEGATION_READONLY"] != "true" || config["OPENLINKER_AGENT_FRESH_SESSIONS"] != "" || config["OPENLINKER_AGENT_PROPOSAL_FILES"] != "" {
				t.Fatal("wrong native role")
			}
		})
	}
}
