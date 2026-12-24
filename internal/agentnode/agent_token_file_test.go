package agentnode

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAgentTokenMayComeFromAPrivateFile(t *testing.T) {
	const token = "synthetic-platform-token"
	directory := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	private := write("private-token-path", token+"\n", 0o600)
	for _, scenario := range []struct {
		name, variable, file, want, refused string
	}{
		{name: "variable", variable: " " + token + " ", want: token},
		{name: "neither"},
		{name: "blank file", variable: token, file: "  ", want: token},
		{name: "file", file: private, want: token},
		{name: "both", variable: token, file: private, refused: "OPENLINKER_AGENT_TOKEN and OPENLINKER_AGENT_TOKEN_FILE are mutually exclusive"},
		{name: "missing", file: filepath.Join(directory, "private-token-path-missing"), refused: "OPENLINKER_AGENT_TOKEN_FILE must be"},
		{name: "empty", file: write("private-token-path-empty", "\n", 0o600), refused: "OPENLINKER_AGENT_TOKEN_FILE must be"},
		{name: "readable by others", file: write("private-token-path-open", token, 0o644), refused: "OPENLINKER_AGENT_TOKEN_FILE must be"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.TrimSpace(scenario.file) != "" {
				t.Skip("private files are checked with POSIX permissions")
			}
			node, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_HTTP_URL": "http://127.0.0.1:9", "OPENLINKER_AGENT_TOKEN": scenario.variable, "OPENLINKER_AGENT_TOKEN_FILE": scenario.file})
			if scenario.refused != "" {
				if err == nil || !strings.Contains(err.Error(), scenario.refused) || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "private-token-path") {
					t.Fatalf("unsafe token file accepted or disclosed: %v", err)
				}
				return
			}
			if err != nil || node.AgentToken != scenario.want {
				t.Fatalf("token = %q, %v", node.AgentToken, err)
			}
		})
	}
}
