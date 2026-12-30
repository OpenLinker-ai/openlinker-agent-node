package agentnode

import (
	"errors"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/hostpolicy"
)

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
