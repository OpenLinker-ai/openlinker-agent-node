package providertest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func NativeAgent(t *testing.T, provider string) (string, string, string) {
	t.Helper()
	if provider != "codex" && provider != "claude" {
		t.Fatal("unsupported native operator")
	}
	label := strings.ToUpper(provider)
	path := os.Getenv("OPENLINKER_TEST_NATIVE_" + label + "_EXECUTABLE")
	if !filepath.IsAbs(path) {
		t.Fatal("missing original installed provider")
	}
	home, work := t.TempDir(), t.TempDir()
	for _, folder := range []string{filepath.Join(home, ".codex"), filepath.Join(home, ".claude"), filepath.Join(work, ".git")} {
		if err := os.Mkdir(folder, 0700); err != nil {
			t.Fatal(err)
		}
	}
	model, name := "gpt-5.4", "AGENTS.md"
	if provider == "claude" {
		model, name = "claude-sonnet-4-6", "CLAUDE.md"
	}
	file := filepath.Join(work, name)
	if err := os.WriteFile(file, []byte("VERIFIED_ORIGINAL_"+label+"_INSTRUCTIONS_6"), 0600); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"HOME": home, "CODEX_HOME": filepath.Join(home, ".codex"), "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
		"OPENLINKER_AGENT_INSTRUCTION_FILE": file, "OPENLINKER_SKILL_PACKAGES_DISABLED": "true",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_AUTOUPDATER": "1",
		"NO_PROXY": "localhost,127.0.0.1,::1", "HTTP_PROXY": "", "HTTPS_PROXY": "", "ALL_PROXY": "",
	} {
		t.Setenv(key, value)
	}
	return path, model, work
}

func prepareNativeHost(t *testing.T, h *NextHostConfig, env map[string]string) {
	t.Helper()
	if !fixtureEndpoint(h.ProviderURL) || h.Role != "child" && h.Role != "session" {
		t.Fatal("missing local native test recipient")
	}
	h.Bin, h.Model, h.Workspace = NativeAgent(t, h.Provider)
	h.Proxy = filepath.Join(t.TempDir(), "proxy")
	WriteMCPFixture(t, h.Proxy, h.Provider)
	h.ModelBase = h.ProviderURL + "/v1"
	if h.EvidenceDir == "" {
		h.EvidenceDir = filepath.Join(t.TempDir(), "readonly")
	}
	env["OPENLINKER_AGENT_INSTRUCTION_FILE"] = os.Getenv("OPENLINKER_AGENT_INSTRUCTION_FILE")
	env["OPENLINKER_SKILL_PACKAGES_DISABLED"] = "true"
	env["OPENLINKER_AGENT_READONLY_BASE_URL"] = h.ModelBase
	env["OPENLINKER_AGENT_READONLY_ROOT"] = h.EvidenceDir
	env["OPENLINKER_AGENT_READONLY_MODEL"] = h.Model
	if h.Provider == "claude" {
		env["OPENLINKER_AGENT_CLAUDE_BASE_URL"] = h.ProviderURL
		t.Setenv("OPENLINKER_AGENT_CLAUDE_BASE_URL", h.ProviderURL)
	}
	if h.Role == "session" {
		env["OPENLINKER_AGENT_FRESH_SESSIONS"] = "true"
		env["OPENLINKER_AGENT_PROPOSAL_FILES"] = "true"
	} else {
		env["OPENLINKER_AGENT_DELEGATION_READONLY"] = "true"
	}
}
