package hostpolicy

import (
	"errors"
	"strings"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/readonly"
)

type Profile struct {
	Provider, Workspace, Executable, Model, Endpoint string
	Environment                                      []string
	Additional                                       bool
}

var errOriginal = errors.New("protected execution requires a verified matching native Agent profile")

func (o Options) Bind(profile Profile) (Options, error) {
	o, err := o.declared(profile)
	if err != nil || !o.ReadOnly.Enabled() {
		return o, err
	}
	version, err := readonly.NativeVersion(profile.Provider, profile.Executable)
	if err != nil {
		return Options{}, errOriginal
	}
	o.ReadOnly.Native.Version = version
	return o, nil
}

func (o Options) declared(profile Profile) (Options, error) {
	if !o.ReadOnly.Enabled() {
		return o, nil
	}
	if !o.disableSkills || profile.Additional || o.ReadOnly.Model != profile.Model {
		return Options{}, errOriginal
	}
	switch profile.Provider {
	case "codex":
		if profile.Endpoint != o.ReadOnly.BaseURL || o.ClaudeBaseURL != "" {
			return Options{}, errOriginal
		}
	case "claude":
		if o.ClaudeBaseURL == "" {
			o.ClaudeBaseURL = profile.Endpoint
		}
		if o.ClaudeBaseURL != strings.TrimSuffix(o.ReadOnly.BaseURL, "/v1") || profile.Endpoint != "" && profile.Endpoint != o.ClaudeBaseURL {
			return Options{}, errOriginal
		}
	default:
		return Options{}, errOriginal
	}
	source, err := agentprompt.OpenSource(profile.Provider, profile.Workspace, o.instructionFile, profile.Executable, profile.Environment)
	if err != nil {
		return Options{}, err
	}
	o.Source = source
	o.ReadOnly.Native = readonly.NativeConfig{
		Provider: profile.Provider, Executable: profile.Executable, Workspace: profile.Workspace,
		InstructionFile: source.File(), Instructions: source.Text(), Verify: source.Verify,
	}
	return o, nil
}
