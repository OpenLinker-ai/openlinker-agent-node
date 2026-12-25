package agentnode

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func isolationValues(t *testing.T, provider string) map[string]string {
	t.Helper()
	if os.Geteuid() == 0 || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("non-root macOS/Linux")
	}
	return map[string]string{"OPENLINKER_URL": "https://core.example/", "OPENLINKER_AGENT_NODE_ADAPTER": provider,
		"OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "native", "OPENLINKER_AGENT_NODE_SESSION_ROOT": filepath.Join(t.TempDir(), "sessions"),
		"OPENLINKER_AGENT_NODE_" + strings.ToUpper(provider) + "_SESSION_REUSE": "true",
		"OPENLINKER_AGENT_NODE_SESSION_NETWORK_DOMAINS":                         `["api.openai.com","api.anthropic.com"]`}
}

func TestNativeIsolationConfigurationReachesBothProductionAdapters(t *testing.T) {
	for _, name := range []string{"codex", "claude"} {
		values := isolationValues(t, name)
		values["OPENLINKER_AGENT_NODE_SESSION_TEMP_ROOT"] = "/tmp/ol-private-temp"
		values["OPENLINKER_AGENT_NODE_HOST_AUTH_CONCURRENCY"] = "client-managed"
		adapter, err := adapterFromEnv(func(k string) string { return values[k] }, name)
		if err != nil {
			t.Fatal(err)
		}
		native := nativeAdapterOf(t, adapter)
		if !native.Config.SessionIsolation.Enabled() || native.Config.SessionIsolation.Namespace != "https://core.example" || !native.Config.SessionReuse || native.Config.SessionIsolation.TempRoot != values["OPENLINKER_AGENT_NODE_SESSION_TEMP_ROOT"] {
			t.Fatal("isolation settings lost")
		}
		if native.Config.HostAuthConcurrency != "client-managed" {
			t.Fatal("host-auth admission policy lost before production provider")
		}
		// Empty explicit environments cannot silently fall back to a personal login.
		native.Config.Env = []string{"PATH=" + os.Getenv("PATH")}
		if err := native.Preflight(context.Background()); err == nil || !strings.Contains(err.Error(), "HOME") {
			t.Fatalf("missing authentication home accepted: %v", err)
		}
	}
}

func TestIsolationKnowsTheSecretsOfTheNode(t *testing.T) {
	t.Chdir(t.TempDir())
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("secret", []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := map[string][]string{
		"codex":  {"OPENLINKER_AGENT_TOKEN_FILE", "OPENLINKER_AGENT_NODE_MTLS_KEY_FILE"},
		"claude": {"OPENLINKER_AGENT_TOKEN_FILE", "OPENLINKER_AGENT_NODE_MTLS_KEY_FILE", "ANTHROPIC_API_KEY_FILE"},
		"acp":    {"OPENLINKER_AGENT_TOKEN_FILE", "OPENLINKER_AGENT_NODE_MTLS_KEY_FILE", "OPENLINKER_AGENT_NODE_ACP_API_KEY_FILE"},
	}
	for provider, files := range settings {
		for _, setting := range append(files, "OPENLINKER_AGENT_NODE_DATA_DIR") {
			for given, want := range map[string]string{"secret": filepath.Join(directory, "secret"), " " + filepath.Join(directory, "secret") + " ": filepath.Join(directory, "secret")} {
				values := isolationValues(t, provider)
				if provider == "acp" {
					delete(values, "OPENLINKER_AGENT_NODE_SESSION_NETWORK_DOMAINS")
					values["OPENLINKER_AGENT_NODE_ACP_AGENT"] = "gemini"
				}
				values[setting] = given
				node, err := NewFromLookup(func(name string) string { return values[name] })
				if err != nil {
					t.Fatalf("%s with %s=%q: %v", provider, setting, given, err)
				}
				isolation := nativeAdapterOf(t, node.Adapter).Config.SessionIsolation
				if setting == "OPENLINKER_AGENT_NODE_DATA_DIR" {
					if isolation.DataDir != want {
						t.Errorf("%s protects the data directory %q, want %q", provider, isolation.DataDir, want)
					}
				} else if !slices.Contains(isolation.PrivatePaths, want) {
					t.Errorf("%s does not protect the file in %s: %v", provider, setting, isolation.PrivatePaths)
				}
			}
		}
	}
}

func nativeAdapterOf(t *testing.T, adapter Adapter) *NativeAdapter {
	t.Helper()
	switch found := adapter.(type) {
	case *CodexAdapter:
		return found.native()
	case *NativeAdapter:
		return found
	}
	t.Fatalf("unexpected adapter %T", adapter)
	return nil
}

func TestNativeIsolationRejectsIgnoredOptionsAndMockBypass(t *testing.T) {
	for _, mode := range []string{"codex", "claude", "http", "openclaw", "command", "a2a"} {
		for _, isolationMode := range []string{"", "off"} {
			if isolationMode == "" && (mode == "codex" || mode == "claude") {
				continue // unset means native for local clients; covered by the default tests
			}
			values := map[string]string{
				"OPENLINKER_AGENT_NODE_HOST_AUTH_CONCURRENCY": "serial",
				"OPENLINKER_AGENT_NODE_SESSION_ISOLATION":     isolationMode,
			}
			if _, err := adapterFromEnv(func(k string) string { return values[k] }, mode); err == nil || !strings.Contains(err.Error(), "HOST_AUTH_CONCURRENCY") {
				t.Fatalf("auth policy ignored outside native mode %s/%s: %v", mode, isolationMode, err)
			}
		}
	}
	for _, mode := range []string{"http", "openclaw", "command", "a2a"} {
		v := isolationValues(t, "codex")
		if _, err := adapterFromEnv(func(k string) string { return v[k] }, mode); err == nil {
			t.Fatalf("isolation ignored for %s", mode)
		}
	}
	for _, change := range []func(map[string]string){
		func(v map[string]string) { v["OPENLINKER_AGENT_NODE_HOST_AUTH_CONCURRENCY"] = "typo-do-not-echo" },
		func(v map[string]string) { v["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = "off" },
		func(v map[string]string) { v["OPENLINKER_URL"] = "https://token@core.example" },
		func(v map[string]string) { v["OPENLINKER_AGENT_NODE_CODEX_MOCK_RESPONSE"] = "fake" },
		func(v map[string]string) { v["OPENLINKER_AGENT_NODE_SESSION_READ_PATHS"] = `["/home/*"]` },
		func(v map[string]string) { v["OPENLINKER_AGENT_NODE_SESSION_NETWORK_DOMAINS"] = `["127.0.0.1"]` },
	} {
		v := isolationValues(t, "codex")
		change(v)
		if _, err := adapterFromEnv(func(k string) string { return v[k] }, "codex"); err == nil {
			t.Fatal("invalid isolation options accepted")
		}
	}
}

func TestDisabledIsolationRejectsExplicitEmptyNativePolicies(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "http", "command"} {
		for _, mode := range []string{"", "off"} {
			if mode == "" && (provider == "codex" || provider == "claude") {
				continue // unset means native for local clients
			}
			for _, key := range []string{"OPENLINKER_AGENT_NODE_SESSION_READ_PATHS", "OPENLINKER_AGENT_NODE_SESSION_NETWORK_DOMAINS"} {
				for _, value := range []string{"[]", " null ", `["synthetic-private-path"]`} {
					node, err := NewFromEnvMap(Env{"OPENLINKER_AGENT_NODE_ADAPTER": provider, "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": mode, key: value})
					if node != nil || err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "SESSION_ISOLATION=native") {
						t.Fatalf("explicit native policy ignored: %s/%s/%s: %v", provider, mode, key, err)
					}
					if strings.Contains(err.Error(), value) {
						t.Fatal("policy diagnostic echoed its value")
					}
				}
			}
		}
	}
}
