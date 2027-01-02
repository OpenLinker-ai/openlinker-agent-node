package agentnode

import (
	"context"
	"sync"
	"time"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/hostpolicy"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

// CodexAdapter preserves the Agent Node configuration surface. Native process,
// prompt, progress, session security, and recovery are owned only by agentexec.
// Legacy Node session maps are not imported; Core history seeds a new session.
type CodexAdapter struct {
	invitedCallerPolicy
	policy               hostpolicy.Options
	SessionIsolation     sessionsandbox.Config
	HostAuthConcurrency  string
	CodexBin             string
	BaseURL              string
	Workspace            string
	Sandbox              string
	Approval             string
	Model                string
	WebSearch            bool
	ImageInput           bool
	FileInput            bool
	ImageInputDoH        string
	ImageTrustedSources  []string
	ImageTrustedOnly     bool
	ImageCAFile          string
	Timeout              time.Duration
	MockResponse         string
	SessionReuse         bool
	SessionStore         string
	Env                  []string
	EnvAllowlist         []string
	DelegationTargets    []string
	DelegationProxyBin   string
	DelegationBrokerRoot string
	once                 sync.Once
	adapter              *NativeAdapter

	// ContinueOnMaxMessages opts into one same-thread follow-up turn after an
	// upstream max_messages stop. Off by default.
	ContinueOnMaxMessages bool

	HostAuthWaitStatusEvent bool
}

func (a *CodexAdapter) native() *NativeAdapter {
	a.once.Do(func() {
		a.adapter = &NativeAdapter{invitedCallerPolicy: a.invitedCallerPolicy, policy: a.policy, Config: agentexec.ProviderConfig{
			Provider: "codex", Bin: a.CodexBin, Workspace: a.Workspace,
			CodexBaseURL:            a.BaseURL,
			SessionIsolation:        a.SessionIsolation,
			HostAuthConcurrency:     a.HostAuthConcurrency,
			HostAuthWaitStatusEvent: a.HostAuthWaitStatusEvent,
			Sandbox:                 a.Sandbox, CodexApproval: a.Approval, Model: a.Model,
			WebSearch: a.WebSearch, CodexImageInput: a.ImageInput, CodexFileInput: a.FileInput, CodexImageInputDoH: a.ImageInputDoH,
			CodexImageInputTrustedSources: a.ImageTrustedSources, CodexImageInputTrustedOnly: a.ImageTrustedOnly,
			CodexImageInputCAFile: a.ImageCAFile,
			Timeout:               a.Timeout, SessionReuse: a.SessionReuse, SessionStore: a.SessionStore,
			Env: a.Env, EnvAllowlist: a.EnvAllowlist,
			DelegationTargets: a.DelegationTargets, DelegationProxyBin: a.DelegationProxyBin,
			DelegationBrokerRoot: a.DelegationBrokerRoot, CodexContinueOnMaxMessages: a.ContinueOnMaxMessages,
		}}
	})
	return a.adapter
}

func (a *CodexAdapter) Preflight(ctx context.Context) error {
	if a.MockResponse != "" {
		return a.invitedCallerPolicy.checkNative(a.SessionIsolation.Enabled(), true)
	}
	return a.native().Preflight(ctx)
}

func (a *CodexAdapter) IsolationLimitations() []string { return a.native().IsolationLimitations() }

func (a *CodexAdapter) RuntimeFeatures() []string {
	if a.MockResponse != "" {
		return nil
	}
	return a.native().RuntimeFeatures()
}

func (a *CodexAdapter) StopLeftovers(ctx context.Context) (int, error) {
	return a.native().StopLeftovers(ctx)
}

func (a *CodexAdapter) MaintainSessions(ctx context.Context) (sessionsandbox.MaintenanceReport, error) {
	return a.native().MaintainSessions(ctx)
}

func (a *CodexAdapter) Run(ctx context.Context, input any, run RunContext) (any, error) {
	if a.MockResponse != "" {
		if err := a.invitedCallerPolicy.checkNative(a.SessionIsolation.Enabled(), true); err != nil {
			return nil, err
		}
		if run.Emit != nil {
			run.Emit("run.message.delta", JSONMap{"text": "Codex is processing the task."})
		}
		return AdapterResult{Status: "success", Output: JSONMap{"handled_by": "codex", "mocked": true, "summary": a.MockResponse},
			Events: []RunEvent{{EventType: "run.message.delta", Payload: JSONMap{"text": a.MockResponse}}}}, nil
	}
	return a.native().Run(ctx, input, run)
}
