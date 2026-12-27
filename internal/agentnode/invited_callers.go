package agentnode

import (
	"errors"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/collabcallers"
)

type invitedCallerPolicy bool

func (enabled invitedCallerPolicy) RuntimeFeatures() []string {
	if !enabled {
		return nil
	}
	return []string{collabcallers.Feature}
}

func (enabled invitedCallerPolicy) acceptsInvitedCallers() bool {
	return bool(enabled)
}

func (enabled invitedCallerPolicy) checkNative(isolated, mock bool) error {
	if !enabled {
		return nil
	}
	if mock {
		return errors.New(collabcallers.Env + " cannot be combined with mock responses")
	}
	if !isolated {
		return errors.New(collabcallers.Env + " requires OPENLINKER_AGENT_NODE_SESSION_ISOLATION=native for Codex and Claude")
	}
	return nil
}
