package agentnode

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestInteractionEnrollmentRequiresOptInAndCompatibleClient(t *testing.T) {
	for _, tc := range []struct {
		enabled, version string
		want, refuse     bool
	}{
		{"", "0.180.0", false, false}, {"true", "0.180.0", true, false}, {"true", "0.153.0", false, true}, {"invalid", "0.180.0", false, true},
	} {
		t.Run(tc.enabled+"-"+tc.version, func(t *testing.T) {
			t.Setenv("OPENLINKER_AGENT_INTERACTIONS", tc.enabled)
			bin := writeFakeCodex(t, "#!/bin/sh\ncase \"$*\" in\n--version) echo 'codex-cli "+tc.version+"';;\n'app-server --help') echo 'app-server generate-json-schema --listen --config --disable';;\n'plugin capabilities') echo '{\"protocol\":\"openlinker.agent-host.v1\",\"delegation_proxy\":true}';;\n*) exit 99;;\nesac\n")
			a := &NativeAdapter{Config: adapters.ProviderConfig{Provider: "codex", Bin: bin, DelegationProxyBin: bin}}
			if slices.Contains(a.RuntimeFeatures(), openlinker.RuntimeInteractionFeature) {
				t.Fatal("unverified preflight advertised interactions")
			}
			err := a.Preflight(context.Background())
			if (err != nil) != tc.refuse {
				t.Fatalf("preflight: %v", err)
			}
			features := a.RuntimeFeatures()
			for _, wanted := range []string{openlinker.RuntimeInteractionFeature, openlinker.RuntimeQuestionFeature, openlinker.RuntimeBoundMCPInteractionFeature} {
				if slices.Contains(features, wanted) != tc.want {
					t.Fatalf("feature set %v", features)
				}
			}
			if slices.Contains(features, openlinker.RuntimeSandboxToolInteractionFeature) {
				t.Fatal("advertised sandbox commands")
			}
			mock := &CodexAdapter{MockResponse: "no live client"}
			if slices.Contains(mock.RuntimeFeatures(), openlinker.RuntimeInteractionFeature) {
				t.Fatal("mock advertised live interactions")
			}
		})
	}
}

func TestInteractionUnverifiedNativeIsolationNotAdvertised(t *testing.T) {
	t.Setenv("OPENLINKER_AGENT_INTERACTIONS", "true")
	a := &NativeAdapter{Config: adapters.ProviderConfig{Provider: "codex", SessionReuse: true}}
	a.Config.SessionIsolation.Mode = "native"
	a.Config.SessionIsolation.Root = t.TempDir()
	if _, err := a.configuredInteractions("0.180.0"); err == nil {
		t.Fatal("unverified native isolation mode advertised interactions")
	}
	if slices.Contains(a.RuntimeFeatures(), openlinker.RuntimeInteractionFeature) {
		t.Fatal("unverified mode enrolled")
	}
}

func TestInteractionProductionHost(t *testing.T) {
	providertest.InteractionHost(t, func(ctx context.Context, h providertest.LiveHost, c providertest.InteractionCase) error {
		config := adapters.ProviderConfig{Provider: c.Name, Bin: c.Bin, Model: c.Model, DelegationProxyBin: c.Proxy, Workspace: c.Workspace, Timeout: 30 * time.Second,
			SessionReuse: true, SessionStore: filepath.Join(t.TempDir(), "sessions.json"), Env: c.Env, EnvAllowlist: []string{"ANTHROPIC_BASE_URL", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "CLAUDE_CODE_TMPDIR"},
			Sandbox: "read-only", CodexApproval: "never", Permission: "dontAsk"}
		if c.Name == "codex" {
			config.CodexBaseURL = c.URL
		}
		n := Node{OpenLinkerURL: h.Platform, Transport: h.Mode, AgentID: h.Agent, AgentToken: h.Token, NodeID: h.Node, DataDir: t.TempDir(), Adapter: &NativeAdapter{Config: config},
			ClaimWait: time.Second, CommandWait: time.Second, HeartbeatInterval: time.Second}
		return n.Start(ctx)
	})
}
