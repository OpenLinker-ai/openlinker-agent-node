package agentnode

import (
	"context"
	"errors"
	"strings"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/hostpolicy"
)

func NativeBinding(ctx context.Context, get EnvLookup) (string, error) {
	unavailable := errors.New("native binding unavailable")
	mode := get("OPENLINKER_AGENT_NODE_ADAPTER")
	if mode == "" {
		mode = inferAdapterMode(get)
	}
	if mode != "codex" && mode != "claude" {
		return "", unavailable
	}
	n, err := NewFromLookup(func(key string) string {
		if key == "OPENLINKER_AGENT_NODE_ADAPTER" {
			return mode
		}
		if strings.HasSuffix(key, "_TOKEN") || strings.HasSuffix(key, "_TOKEN_FILE") || strings.HasPrefix(key, "OPENLINKER_AGENT_NODE_MTLS_") {
			return ""
		}
		return get(key)
	})
	if err != nil {
		return "", unavailable
	}
	var a *NativeAdapter
	switch adapter := n.Adapter.(type) {
	case *CodexAdapter:
		a = adapter.native()
	case *NativeAdapter:
		a = adapter
	}
	if a == nil || !a.policy.ReadOnly.Enabled() || a.Preflight(ctx) != nil || ctx.Err() != nil {
		return "", unavailable
	}
	return a.preparedPolicy.VerifiedBinding("node_readonly_v1", a.protected.Load())
}

func ordinaryCredentialPresent(provider string, environment []string) bool {
	key := "CODEX_API_KEY"
	if provider == "claude" {
		key = "ANTHROPIC_API_KEY"
	} else if provider != "codex" {
		return false
	}
	found := false
	for _, entry := range environment {
		name, value, _ := strings.Cut(entry, "=")
		if name != key {
			continue
		}
		if found || strings.TrimSpace(value) == "" {
			return false
		}
		found = true
	}
	return found
}

func configureProtectedAdapter(get EnvLookup, adapter Adapter) error {
	options, err := hostpolicy.FromEnv(get)
	if err != nil || !options.Enabled() {
		return err
	}
	switch a := adapter.(type) {
	case *CodexAdapter:
		if a.MockResponse != "" || a.SessionIsolation.Enabled() {
			return errors.New("protected execution requires the standard Codex provider")
		}
		a.policy = options
	case *NativeAdapter:
		if a.Config.Provider == "acp" {
			return errors.New("protected execution is not available for ACP agents")
		}
		if a.Config.SessionIsolation.Enabled() {
			return errors.New("protected execution requires a standard native provider")
		}
		a.policy = options
	default:
		return errors.New("protected execution unavailable for the selected adapter")
	}
	return nil
}

func protectedSupport(adapter Adapter) *hostpolicy.Support {
	switch a := adapter.(type) {
	case *CodexAdapter:
		if a.MockResponse == "" {
			return a.native().protected.Load()
		}
	case *NativeAdapter:
		return a.protected.Load()
	}
	return nil
}
