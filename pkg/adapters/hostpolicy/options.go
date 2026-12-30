package hostpolicy

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/readonly"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const ArtifactSourceEnv = "OPENLINKER_AGENT_ARTIFACT_TEXT_SOURCE"

type Options struct {
	Batch           bool
	ReadOnly        readonly.Config
	Source          *agentprompt.Source `json:"-"`
	ClaudeBaseURL   string              `json:"-"`
	instructionFile string
	disableSkills   bool
}

type Support struct {
	Batch    bool
	Client   *readonly.Client
	Features []string
}

func (o Options) VerifiedBinding(channel string, support *Support) (string, error) {
	if support == nil || support.Client == nil || o.Source == nil || o.Source.Verify() != nil {
		return "", errOriginal
	}
	token, ok := openlinker.RuntimeNativeIsolationBinding(support.Features)
	if !ok || token != support.Client.NativeBinding() {
		return "", errOriginal
	}
	current, err := readonly.NativeBinding(o.ReadOnly, channel)
	if err != nil || current != token {
		return "", errOriginal
	}
	return token, nil
}

func FromEnv(get func(string) string) (Options, error) {
	var opts Options
	for _, flag := range []struct {
		name  string
		field *bool
	}{
		{"OPENLINKER_AGENT_DELEGATION_BATCH", &opts.Batch},
		{"OPENLINKER_AGENT_FRESH_SESSIONS", &opts.ReadOnly.Fresh},
		{"OPENLINKER_AGENT_PROPOSAL_FILES", &opts.ReadOnly.Files},
		{"OPENLINKER_AGENT_DELEGATION_READONLY", &opts.ReadOnly.Child},
	} {
		if value := strings.TrimSpace(get(flag.name)); value != "" {
			enabled, err := strconv.ParseBool(value)
			if err != nil {
				return Options{}, errors.New(flag.name + " must be a boolean")
			}
			*flag.field = enabled
		}
	}
	if opts.ReadOnly.Enabled() {
		opts.instructionFile = get("OPENLINKER_AGENT_INSTRUCTION_FILE")
		opts.disableSkills, _ = strconv.ParseBool(get("OPENLINKER_SKILL_PACKAGES_DISABLED"))
		opts.ClaudeBaseURL = get("OPENLINKER_AGENT_CLAUDE_BASE_URL")
		opts.ReadOnly.Root = get("OPENLINKER_AGENT_READONLY_ROOT")
		opts.ReadOnly.BaseURL = get("OPENLINKER_AGENT_READONLY_BASE_URL")
		opts.ReadOnly.Model = get("OPENLINKER_AGENT_READONLY_MODEL")
		opts.ReadOnly.KeyFile = get("OPENLINKER_AGENT_READONLY_KEY_FILE")
		if err := opts.ReadOnly.Validate(); err != nil {
			return Options{}, err
		}
	}
	return opts, nil
}

func (o Options) Enabled() bool {
	return o.Batch || o.ReadOnly.Enabled()
}

func (o Options) Check(provider, version, profile string, targets []string) error {
	if !o.Enabled() {
		return nil
	}
	if profile != "" && profile != "standard" || !agentdelegation.VerifiedProvider(provider, version) {
		return errors.New("protected execution requires a verified standard provider")
	}
	if o.ReadOnly.Enabled() && (o.Source == nil || o.ReadOnly.Native.Provider != provider || o.ReadOnly.Native.Version != version || o.Source.Verify() != nil) {
		return errOriginal
	}
	if o.Batch && (len(targets) < 2 || agentdelegation.ValidateTargets(targets) != nil) {
		return errors.New("batch delegation requires at least two allowed targets")
	}
	return nil
}

func (o Options) Prepare(ctx context.Context, channel, provider, version, profile string, targets []string) (*Support, error) {
	if !o.Enabled() {
		return nil, nil
	}
	if err := o.Check(provider, version, profile, targets); err != nil {
		return nil, err
	}
	s := &Support{Batch: o.Batch}
	if o.ReadOnly.Enabled() {
		client, err := readonly.Open(ctx, o.ReadOnly, channel)
		if err != nil {
			return nil, err
		}
		s.Client = client
		s.Features = append(s.Features, openlinker.RuntimeNativeIsolationFeature, client.NativeBinding())
		if _, valid := openlinker.RuntimeNativeIsolationBinding(s.Features); !valid {
			return nil, errOriginal
		}
	}
	if o.ReadOnly.Fresh {
		s.Features = append(s.Features, openlinker.RuntimeFreshSessionFeature)
	}
	if o.ReadOnly.Files {
		s.Features = append(s.Features, openlinker.RuntimeReadOnlyInputFeature)
	}
	if o.Batch || o.ReadOnly.Child {
		s.Features = append(s.Features, openlinker.RuntimeDelegationBatchFeature, openlinker.RuntimeDelegationJoinPendingFeature)
	}
	if o.ReadOnly.Child {
		s.Features = append(s.Features, openlinker.RuntimeDelegationReadOnlyFeature)
		if o.Batch {
			s.Features = append(s.Features, openlinker.RuntimeDelegationParentFeature)
		}
	}
	return s, nil
}
