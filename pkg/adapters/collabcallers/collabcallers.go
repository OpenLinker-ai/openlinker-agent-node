package collabcallers

import (
	"errors"
	"strings"
)

const Feature = "collab_callers.v1"
const Env = "OPENLINKER_AGENT_NODE_ACCEPT_INVITED_CALLERS"

func FromEnv(get func(string) string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(get(Env))) {
	case "", "0", "false", "no", "off":
		return false, nil
	case "1", "true", "yes", "on":
		return true, nil
	default:
		return false, errors.New(Env + " must be a boolean")
	}
}
