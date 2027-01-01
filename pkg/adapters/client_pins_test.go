package adapters

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestPinnedClientsMatchTheSupportedMinimums(t *testing.T) {
	const codex, claude = "@openai/codex", "@anthropic-ai/claude-code"
	for set, want := range map[string]map[string]string{
		".":     {codex: MinimumCodexVersion, claude: isolationMinimums["linux"]["claude"].version},
		"macos": {codex: isolationMinimums["darwin"]["codex"].version, claude: isolationMinimums["darwin"]["claude"].version},
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "tools", "native-client-tests", set, "package.json"))
		if err != nil {
			t.Fatal(err)
		}
		var manifest struct {
			Dependencies map[string]string `json:"dependencies"`
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			t.Fatal(err)
		}
		for name, version := range want {
			if version == "" || manifest.Dependencies[name] != version {
				t.Errorf("%s pins %s %q, but the supported minimum is %q", set, name, manifest.Dependencies[name], version)
			}
		}
	}
}
