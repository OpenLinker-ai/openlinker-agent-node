package agentnode

import (
	"encoding/json"
	"strings"
	"testing"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
)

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
			if strings.Contains(string(report), "host_auth_wait_status_event") {
				t.Fatalf("the default configuration report changed shape: %s", report)
			}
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
	for _, adapter := range []string{"http", "openclaw", "command", "a2a"} {
		values := map[string]string{"OPENLINKER_AGENT_NODE_ADAPTER": adapter, HostAuthWaitStatusEventEnvironment: "true"}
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
