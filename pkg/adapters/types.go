package adapters

import (
	"context"
	"fmt"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/skillpackages"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type ProviderConfig struct {
	Original       *agentprompt.Source `json:"-"`
	interactions   agentdelegation.Interactions
	boundMCPTools  []agentdelegation.BoundTool
	boundMCPDigest string
	// SessionIsolation is experimental; its configuration is not a stable API.
	SessionIsolation sessionsandbox.Config
	// HostAuthConcurrency is experimental: native mode defaults to serial
	// Node client execution per OS user/provider; client-managed opts out.
	HostAuthConcurrency     string
	HostAuthWaitStatusEvent bool
	sandbox                 *sessionsandbox.Session
	seller                  *ProviderConfig
	guard                   *sessionsandbox.Guard
	toolPolicy              *nativeToolPolicy
	runtimeReadPaths        []string
	codexGatewayKey         string
	withheldKeys            []string
	DelegationTargets       []string
	DelegationProxyBin      string
	DelegationBrokerRoot    string
	DelegationSocket        string
	DelegationBatch         bool
	// Version is supplied by the embedding executable for provider metadata.
	Version      string
	Provider     string
	Bin          string
	Workspace    string
	Model        string
	Sandbox      string
	Permission   string
	AllowedTools []string
	Timeout      time.Duration
	SessionReuse bool
	SessionStore string
	WebSearch    bool
	// CodexImageInput downloads top-level image_url/*_image_url input links
	// and sends them as Codex localImage inputs. Off by default.
	CodexImageInput bool
	// CodexFileInput downloads top-level file_url/*_file_url (and _urls
	// array) links of any type into the run's private input directory and
	// lists them in the prompt; they are never sent as images. Off by
	// default and independent of CodexImageInput. The DoH, trusted-source
	// and CA options below apply to both.
	CodexFileInput bool
	// CodexImageInputDoH optionally resolves image hosts through
	// https://<public IP>/<path> DNS-over-HTTPS instead of host DNS.
	CodexImageInputDoH string
	// CodexImageInputTrustedSources lists exact http(s)://host[:port] image
	// origins (for example private storage) exempt from the public-address
	// rule; TrustedOnly rejects all other links. CAFile adds PEM roots.
	CodexImageInputTrustedSources []string
	CodexImageInputTrustedOnly    bool
	CodexImageInputCAFile         string
	CodexApproval                 string
	CodexBaseURL                  string
	ClaudeBaseURL                 string
	Env                           []string
	EnvAllowlist                  []string
	ExecutionProfile              string

	// CodexContinueOnMaxMessages sends one fixed follow-up turn on the same
	// native thread when a turn stops at the upstream max_messages limit.
	CodexContinueOnMaxMessages bool

	ACPAgent            *acpagent.Definition
	ACPAPIKey           string
	ACPBaseURL          string
	ACPMaxModelRequests int64
}

type ConversationContext struct {
	ID                   string                `json:"id"`
	SessionKey           string                `json:"session_key"`
	ProtocolContextID    string                `json:"protocol_context_id,omitempty"`
	RootContextID        string                `json:"root_context_id,omitempty"`
	CurrentRunID         string                `json:"current_run_id"`
	CurrentProtocolTask  string                `json:"current_protocol_task_id,omitempty"`
	HistoryBeforeCurrent []ConversationMessage `json:"history_before_current,omitempty"`
	Truncated            bool                  `json:"truncated"`
	Source               string                `json:"source"`
}

type ConversationMessage struct {
	RunID         string         `json:"run_id"`
	EventSequence *int32         `json:"event_sequence,omitempty"`
	Role          string         `json:"role"`
	Content       string         `json:"content"`
	Payload       map[string]any `json:"payload,omitempty"`
	CreatedAt     string         `json:"created_at,omitempty"`
}

type RunContext struct {
	Batches                    agentdelegation.Batches
	Interactions               agentdelegation.Interactions
	MCPSnapshot                any
	BoundMCPTools              []agentdelegation.BoundTool
	BoundMCPDigest             string
	PackageSnapshot            any
	SkillPackagesAlreadyLoaded bool
	SkillPackagesDigest        string
	LoadedSkillPackages        []skillpackages.Package
	ReadDelegatedRun           func(context.Context, string) (*openlinker.RuntimeDelegatedRun, error)
	DelegationSocket           string
	DelegationProxyBin         string
	RunID                      string
	AgentID                    string
	AttemptDeadlineAt          time.Time
	RunDeadlineAt              time.Time
	Authority                  *openlinker.RuntimeAuthorityContext
	Input                      any
	Metadata                   map[string]any
	A2A                        map[string]any
	Conversation               *ConversationContext
	RuntimeExtensions          *openlinker.RuntimeExtensions
	Emit                       func(string, any) error
	CallAgent                  func(context.Context, string, any, openlinker.RuntimeCallOptions) (any, error)
}

type Provider interface {
	Run(context.Context, RunContext) (openlinker.RuntimeResult, error)
}

func NewProvider(config ProviderConfig) (Provider, error) {
	config.Provider = strings.ToLower(strings.TrimSpace(config.Provider))
	if err := validateSessionIsolation(config); err != nil {
		return nil, err
	}
	if _, err := codexImageFetcherFor(config, false); err != nil {
		return nil, err
	}
	var provider Provider
	switch strings.ToLower(strings.TrimSpace(config.Provider)) {
	case "codex":
		provider = CodexProvider{Config: config}
	case "claude":
		provider = ClaudeProvider{Config: config}
	case "acp":
		if err := validateAgentSettings(config); err != nil {
			return nil, err
		}
		provider = ACPProvider{Config: config}
	default:
		return nil, fmt.Errorf("provider must be codex, claude or acp")
	}
	switch strings.ToLower(strings.TrimSpace(config.ExecutionProfile)) {
	case "", "standard":
		return withDelegation(provider, config)
	default:
		return nil, fmt.Errorf("bridge execution profile must be standard; deep execution requires Plugin")
	}
}

func failedResult(code, message string) openlinker.RuntimeResult {
	return openlinker.RuntimeResult{
		Status: "failed",
		Error:  &openlinker.RuntimeHandlerError{Code: code, Message: message},
	}
}
