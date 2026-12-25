//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/internal/agentnode"
	"github.com/OpenLinker-ai/openlinker-agent-node/internal/servicehost"
)

func privatePaths(t *testing.T, node *agentnode.Node) []string {
	t.Helper()
	switch adapter := node.Adapter.(type) {
	case *agentnode.CodexAdapter:
		return adapter.SessionIsolation.PrivatePaths
	case *agentnode.NativeAdapter:
		return adapter.Config.SessionIsolation.PrivatePaths
	}
	t.Fatalf("unexpected adapter %T", node.Adapter)
	return nil
}

func TestIsolationKnowsWhereServicesKeepTheirSecrets(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("native isolation needs a non-root user")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	configurations := []string{""}
	if runtime.GOOS == "linux" {
		configurations = append(configurations, filepath.Join(t.TempDir(), "configuration"))
	}
	for _, configuration := range configurations {
		t.Setenv("XDG_CONFIG_HOME", configuration)
		host, err := servicehost.New()
		if err != nil {
			t.Fatal(err)
		}
		for _, adapter := range []string{"codex", "claude", "acp"} {
			for _, mode := range []string{"", "off"} {
				values := map[string]string{
					"HOME": home, "XDG_CONFIG_HOME": configuration, "OPENLINKER_URL": "https://core.example",
					"OPENLINKER_AGENT_NODE_ADAPTER": adapter, "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": mode,
				}
				if adapter == "acp" {
					values["OPENLINKER_AGENT_NODE_ACP_AGENT"] = "gemini"
				}
				node, err := agentnode.NewFromLookup(func(key string) string { return values[key] })
				if err != nil {
					t.Fatal(err)
				}
				private := privatePaths(t, node)
				if mode == "off" {
					if len(private) != 0 {
						t.Errorf("%s without isolation protects %v", adapter, private)
					}
					continue
				}
				if !slices.Contains(private, filepath.Dir(host.ServiceDir("review"))) {
					t.Errorf("%s does not protect the service directory %s: %v", adapter, host.ServiceDir("review"), private)
				}
			}
		}
	}
}
