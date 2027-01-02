package agentnode

import (
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"testing"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
)

func reportedFeatures(optional ...string) string {
	names := append([]string{"assignment_confirm", "cancel", "event_ack", "lease_fence", "persistent_spool", "renew", "result_ack", "resume", "session_drain"}, optional...)
	slices.Sort(names)
	return `"runtime_features":["` + strings.Join(names, `","`) + `"]`
}

func nativeFeatures(provider string, isolated ...string) string {
	return reportedFeatures(append(isolated, "delegated_run_read.v1", "mcp_bindings.v1", "skill_packages.v1", "skill_packages."+provider+".v1")...)
}

func nativeProviderConfig(t *testing.T, node *Node) agentexec.ProviderConfig {
	t.Helper()
	switch adapter := node.Adapter.(type) {
	case *CodexAdapter:
		return adapter.native().Config
	case *NativeAdapter:
		return adapter.Config
	default:
		t.Fatalf("unexpected adapter %T", node.Adapter)
		return agentexec.ProviderConfig{}
	}
}

func TestHostAuthWaitStatusEventIsOffByDefault(t *testing.T) {
	withPhysicalMemory(t, 64<<30, nil)
	if HostAuthWaitStatusEventEnvironment != "OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT" {
		t.Fatalf("variable name = %s", HostAuthWaitStatusEventEnvironment)
	}
	for _, provider := range []string{"codex", "claude"} {
		for _, value := range []string{"", "false", "0", "off", "no"} {
			values := isolationValues(t, provider)
			if value != "" {
				values[HostAuthWaitStatusEventEnvironment] = value
			}
			node, err := NewFromLookup(func(key string) string { return values[key] })
			if err != nil {
				t.Fatal(err)
			}
			if nativeProviderConfig(t, node).HostAuthWaitStatusEvent {
				t.Fatalf("%s enables the wait status event for %q", provider, value)
			}
			report, err := json.Marshal(node.ConfigurationReport())
			if err != nil {
				t.Fatal(err)
			}
			want := `{"version":"` + AgentNodeVersion + `","scope":"configured_policy","provider_preflight":"not_run","capacity":1,"accept_invited_callers":false,` + nativeFeatures(provider, "session_isolation.v1") +
				`,"native":{"provider":"` + provider + `","web_search":true,"session_isolation":"native","session_reuse":true,"host_auth_concurrency":"serial","mock":false,` +
				`"session_limits":{"max_file_mb":2048,"max_disk_mb":10240,"max_memory_mb":8192,"max_processes":512,"min_free_disk_mb":1024,"retention_days":30}}`
			if provider == "codex" && runtime.GOOS == "darwin" {
				want += `,"warnings":["codex_programs_visible_on_macos"]`
			}
			if want += "}"; string(report) != want {
				t.Fatalf("the default configuration report has another shape:\n%s\nwant:\n%s", report, want)
			}
		}
	}
}

func TestDefaultConfigurationReportsKeepTheirShape(t *testing.T) {
	workspace := t.TempDir()
	for _, scenario := range []struct {
		values map[string]string
		want   string
	}{
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "http", "OPENLINKER_AGENT_NODE_HTTP_URL": "http://127.0.0.1:1/run"},
			want: `{"version":"` + AgentNodeVersion + `","scope":"configured_policy","provider_preflight":"not_run","capacity":1,"accept_invited_callers":false,` + reportedFeatures() + `}`},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "codex", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off", "OPENLINKER_AGENT_NODE_CODEX_WORKSPACE": workspace},
			want: `{"version":"` + AgentNodeVersion + `","scope":"configured_policy","provider_preflight":"not_run","capacity":1,"accept_invited_callers":false,` + nativeFeatures("codex") + `,"native":{"provider":"codex","web_search":true,"session_isolation":"off","session_reuse":false,"mock":false},"warnings":["native_isolation_disabled"]}`},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "claude", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off", "OPENLINKER_AGENT_NODE_CLAUDE_WORKSPACE": workspace},
			want: `{"version":"` + AgentNodeVersion + `","scope":"configured_policy","provider_preflight":"not_run","capacity":1,"accept_invited_callers":false,` + nativeFeatures("claude") + `,"native":{"provider":"claude","web_search":true,"session_isolation":"off","session_reuse":false,"mock":false},"warnings":["native_isolation_disabled"]}`},
	} {
		for _, value := range []string{"", "false"} {
			values := map[string]string{HostAuthWaitStatusEventEnvironment: value}
			for key, setting := range scenario.values {
				values[key] = setting
			}
			node, err := NewFromLookup(func(key string) string { return values[key] })
			if err != nil {
				t.Fatal(err)
			}
			report, err := json.Marshal(node.ConfigurationReport())
			if err != nil || string(report) != scenario.want {
				t.Fatalf("default report for %s:\n%s\nwant:\n%s (%v)", scenario.values["OPENLINKER_AGENT_NODE_ADAPTER"], report, scenario.want, err)
			}
		}
	}
}

func TestAdapterExecutableNamesItsSetting(t *testing.T) {
	workspace := t.TempDir()
	for _, scenario := range []struct {
		values              map[string]string
		setting, executable string
	}{
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "http"}},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "a2a"}},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "command", "OPENLINKER_AGENT_NODE_COMMAND": "my-agent"},
			setting: "OPENLINKER_AGENT_NODE_COMMAND", executable: "my-agent"},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "claude", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off", "OPENLINKER_AGENT_NODE_CLAUDE_WORKSPACE": workspace},
			setting: "OPENLINKER_AGENT_NODE_CLAUDE_BIN", executable: "claude"},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "codex", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off", "OPENLINKER_AGENT_NODE_CODEX_WORKSPACE": workspace,
			"OPENLINKER_AGENT_NODE_CODEX_BIN": "/opt/tools/codex"}, setting: "OPENLINKER_AGENT_NODE_CODEX_BIN", executable: "/opt/tools/codex"},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "codex", "OPENLINKER_AGENT_NODE_CODEX_MOCK_RESPONSE": "mock"}},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "acp", "OPENLINKER_AGENT_NODE_ACP_AGENT": "gemini", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off", "OPENLINKER_AGENT_NODE_ACP_WORKSPACE": workspace},
			setting: "OPENLINKER_AGENT_NODE_ACP_BIN", executable: "gemini"},
		{values: map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": "acp", "OPENLINKER_AGENT_NODE_ACP_AGENT": "gemini", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION": "off", "OPENLINKER_AGENT_NODE_ACP_WORKSPACE": workspace,
			"OPENLINKER_AGENT_NODE_ACP_BIN": "/opt/tools/gemini"}, setting: "OPENLINKER_AGENT_NODE_ACP_BIN", executable: "/opt/tools/gemini"},
	} {
		node, err := NewFromLookup(func(key string) string { return scenario.values[key] })
		if err != nil {
			t.Fatal(err)
		}
		setting, executable := node.AdapterExecutable()
		if setting != scenario.setting || executable != scenario.executable {
			t.Fatalf("%v: executable = %q %q", scenario.values, setting, executable)
		}
	}
}

func TestHostAuthWaitStatusEventReachesBothProviders(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, value := range []string{"true", "1", "on", "yes", " TRUE "} {
			values := isolationValues(t, provider)
			values[HostAuthWaitStatusEventEnvironment] = value
			node, err := NewFromLookup(func(key string) string { return values[key] })
			if err != nil {
				t.Fatal(err)
			}
			if !nativeProviderConfig(t, node).HostAuthWaitStatusEvent {
				t.Fatalf("%s ignores %q", provider, value)
			}
			report, err := json.Marshal(node.ConfigurationReport())
			if err != nil || !strings.Contains(string(report), `"host_auth_wait_status_event":true`) {
				t.Fatalf("configuration report = %s %v", report, err)
			}
		}
	}
}

func TestHostAuthWaitStatusEventRejectsTyposAndUnisolatedAdapters(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		values := isolationValues(t, provider)
		values[HostAuthWaitStatusEventEnvironment] = "private-typo-value"
		_, err := NewFromLookup(func(key string) string { return values[key] })
		if err == nil || !strings.Contains(err.Error(), HostAuthWaitStatusEventEnvironment) || strings.Contains(err.Error(), "private-typo-value") {
			t.Fatalf("%s typo error = %v", provider, err)
		}
		off := map[string]string{
			"OPENLINKER_AGENT_NODE_ADAPTER":                                     provider,
			"OPENLINKER_AGENT_NODE_SESSION_ISOLATION":                           "off",
			"OPENLINKER_AGENT_NODE_" + strings.ToUpper(provider) + "_WORKSPACE": t.TempDir(),
			HostAuthWaitStatusEventEnvironment:                                  "true",
		}
		_, err = NewFromLookup(func(key string) string { return off[key] })
		if err == nil || !strings.Contains(err.Error(), "HOST_AUTH_WAIT_STATUS_EVENT requires native") {
			t.Fatalf("%s without isolation = %v", provider, err)
		}
		off[HostAuthWaitStatusEventEnvironment] = "false"
		if _, err = NewFromLookup(func(key string) string { return off[key] }); err != nil {
			t.Fatalf("%s rejected an explicit off: %v", provider, err)
		}
	}
	for _, adapter := range []string{"http", "openclaw", "command", "a2a", "acp"} {
		values := map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": adapter, HostAuthWaitStatusEventEnvironment: "true"}
		if adapter == "acp" {
			values["OPENLINKER_AGENT_NODE_ACP_AGENT"] = "gemini"
			values["OPENLINKER_URL"] = "https://core.example"
			values["HOME"] = t.TempDir()
		}
		_, err := NewFromLookup(func(key string) string { return values[key] })
		if err == nil || !strings.Contains(err.Error(), "HOST_AUTH_WAIT_STATUS_EVENT requires native") {
			t.Fatalf("%s accepted a native-only setting: %v", adapter, err)
		}
		values[HostAuthWaitStatusEventEnvironment] = "false"
		if _, err = NewFromLookup(func(key string) string { return values[key] }); err != nil {
			t.Fatalf("%s rejected an explicit off: %v", adapter, err)
		}
		values[HostAuthWaitStatusEventEnvironment] = "typo"
		if _, err = NewFromLookup(func(key string) string { return values[key] }); err == nil {
			t.Fatalf("%s accepted a typo", adapter)
		}
	}
}
