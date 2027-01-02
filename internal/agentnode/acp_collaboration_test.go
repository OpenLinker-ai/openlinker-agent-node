package agentnode

import (
	"strings"
	"testing"
)

func TestACPRejectsCollaborationSettingsItCannotApply(t *testing.T) {
	for setting, isolation := range map[string]string{
		invitedCallerSwitch:                 "",
		"OPENLINKER_AGENT_DELEGATION_BATCH": "off",
	} {
		t.Run(setting, func(t *testing.T) {
			env := defaultIsolationEnv(t, "acp")
			env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = isolation
			if _, err := NewFromEnvMap(env); err != nil {
				t.Fatal(err)
			}
			env[setting] = "true"
			node, err := NewFromEnvMap(env)
			if node != nil || err == nil || !strings.Contains(err.Error(), "ACP") {
				t.Fatalf("an ACP agent silently accepted %s: %v", setting, err)
			}
		})
	}
}
