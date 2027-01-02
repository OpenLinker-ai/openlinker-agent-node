package agentnode

import (
	"encoding/json"
	"runtime"
	"strings"
	"time"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

// ConfigurationReport is an allowlisted policy summary. It deliberately omits
// credentials, endpoints, identities, paths, model names and arbitrary env values.
// Loading configuration does not run provider/OS preflight or verify enforcement.
type ConfigurationReport struct {
	Version              string              `json:"version"`
	Scope                string              `json:"scope"`
	ProviderPreflight    string              `json:"provider_preflight"`
	Capacity             int64               `json:"capacity"`
	AcceptInvitedCallers bool                `json:"accept_invited_callers"`
	RuntimeFeatures      []string            `json:"runtime_features"`
	Native               *NativePolicyReport `json:"native,omitempty"`
	Warnings             []string            `json:"warnings,omitempty"`
}

type NativePolicyReport struct {
	Provider            string `json:"provider"`
	Agent               string `json:"agent,omitempty"`
	WebSearch           *bool  `json:"web_search,omitempty"`
	SessionIsolation    string `json:"session_isolation"`
	SessionReuse        bool   `json:"session_reuse"`
	Permission          string `json:"permission,omitempty"`
	MaxModelRequests    *int64 `json:"max_model_requests,omitempty"`
	HostAuthConcurrency string `json:"host_auth_concurrency,omitempty"`
	Mock                bool   `json:"mock"`

	SessionLimits *SessionLimitsReport `json:"session_limits,omitempty"`

	// Reported only when enabled, so existing reports keep their shape.
	CodexContinueOnMaxMessages bool `json:"codex_continue_on_max_messages,omitempty"`
	HostAuthWaitStatusEvent    bool `json:"host_auth_wait_status_event,omitempty"`
}

type SessionLimitsReport struct {
	MaxFileMB     uint64 `json:"max_file_mb"`
	MaxDiskMB     uint64 `json:"max_disk_mb"`
	MaxMemoryMB   uint64 `json:"max_memory_mb"`
	MaxProcesses  int    `json:"max_processes"`
	MinFreeDiskMB uint64 `json:"min_free_disk_mb"`
	RetentionDays int    `json:"retention_days"`
}

func sessionLimitsReport(config sessionsandbox.Config) *SessionLimitsReport {
	return &SessionLimitsReport{
		MaxFileMB: config.Limits.MaxFileBytes >> 20, MaxDiskMB: config.Limits.MaxDiskBytes >> 20,
		MaxMemoryMB: config.Limits.MaxMemoryBytes >> 20, MaxProcesses: config.Limits.MaxProcesses,
		MinFreeDiskMB: config.Limits.MinFreeDiskBytes >> 20, RetentionDays: int(config.Retention / (24 * time.Hour)),
	}
}

func (node *Node) ConfigurationReport() ConfigurationReport {
	report := ConfigurationReport{Version: AgentNodeVersion, Scope: "configured_policy", ProviderPreflight: "not_run", Capacity: node.Capacity, RuntimeFeatures: node.registeredFeatures()}
	if policy, ok := node.Adapter.(interface{ acceptsInvitedCallers() bool }); ok {
		report.AcceptInvitedCallers = policy.acceptsInvitedCallers()
	}
	for _, warning := range adapterConfigurationWarnings(node.Adapter) {
		report.Warnings = append(report.Warnings, warning.code)
	}
	var config agentexec.ProviderConfig
	mock := false
	switch adapter := node.Adapter.(type) {
	case *CodexAdapter:
		config, mock = adapter.native().Config, adapter.MockResponse != ""
	case *NativeAdapter:
		config = adapter.Config
	default:
		return report
	}
	policy := &NativePolicyReport{Provider: config.Provider, SessionIsolation: "off", SessionReuse: config.SessionReuse, Mock: mock}
	switch config.Provider {
	case "codex", "claude":
		policy.WebSearch = &config.WebSearch
	case "acp":
		describeAgent(policy, config)
	default:
		return report
	}
	policy.CodexContinueOnMaxMessages = config.Provider == "codex" && config.CodexContinueOnMaxMessages
	if config.SessionIsolation.Enabled() {
		policy.SessionIsolation = "native"
		policy.SessionLimits = sessionLimitsReport(config.SessionIsolation)
		if config.Provider != "acp" {
			policy.HostAuthConcurrency = defaultString(config.HostAuthConcurrency, "serial")
			policy.HostAuthWaitStatusEvent = config.HostAuthWaitStatusEvent
		}
		if policy.HostAuthConcurrency == "serial" && node.Capacity > 1 {
			report.Warnings = append(report.Warnings, "serial_host_auth_capacity_gt_one")
		}
		report.Warnings = append(report.Warnings, clientLimitationWarnings(config, runtime.GOOS)...)
	} else {
		report.Warnings = append(report.Warnings, "native_isolation_disabled")
	}
	if mock {
		report.Warnings = append(report.Warnings, "mock_provider_enabled")
	}
	report.Native = policy
	return report
}

func clientLimitationWarnings(config agentexec.ProviderConfig, system string) []string {
	if config.Provider == "codex" && system == "darwin" && config.SessionIsolation.Enabled() {
		return []string{"codex_programs_visible_on_macos"}
	}
	return nil
}

func describeAgent(policy *NativePolicyReport, config agentexec.ProviderConfig) {
	if config.ACPAgent != nil {
		policy.Agent = config.ACPAgent.ID
	}
	if config.SessionIsolation.Enabled() {
		policy.MaxModelRequests = &config.ACPMaxModelRequests
	} else {
		policy.Permission = defaultString(config.Permission, "reject")
	}
}

func (node *Node) logConfigurationReport() {
	if node.Logger == nil {
		return
	}
	report := node.ConfigurationReport()
	if report.Native == nil {
		return
	}
	// This runs before Preflight: no log field claims that a policy was enforced.
	raw, err := json.Marshal(report)
	if err == nil {
		node.Logger.Printf("native configuration: %s", raw)
	}
}

// adapterConfigurationWarning names an adapter setting that loads successfully
// but makes every Run fail. Codes are stable and allowlisted; messages name
// only the environment variable, never its value.
type adapterConfigurationWarning struct {
	code     string
	variable string
}

// adapterConfigurationWarnings mirrors the exact "is required" checks that each
// adapter's Run performs, so a warning never disagrees with execution.
func adapterConfigurationWarnings(adapter Adapter) []adapterConfigurationWarning {
	missingHTTP := adapterConfigurationWarning{code: "http_adapter_url_missing", variable: "OPENLINKER_AGENT_NODE_HTTP_URL"}
	missingCommand := adapterConfigurationWarning{code: "command_adapter_command_missing", variable: "OPENLINKER_AGENT_NODE_COMMAND"}
	missingA2A := adapterConfigurationWarning{code: "a2a_adapter_base_url_missing", variable: "OPENLINKER_AGENT_NODE_A2A_BASE_URL"}
	switch value := adapter.(type) {
	case HTTPAdapter:
		if value.URL == "" {
			return []adapterConfigurationWarning{missingHTTP}
		}
	case *HTTPAdapter:
		if value != nil && value.URL == "" {
			return []adapterConfigurationWarning{missingHTTP}
		}
	case CommandAdapter:
		if value.Command == "" {
			return []adapterConfigurationWarning{missingCommand}
		}
	case *CommandAdapter:
		if value != nil && value.Command == "" {
			return []adapterConfigurationWarning{missingCommand}
		}
	case A2AAdapter:
		if strings.TrimSpace(value.BaseURL) == "" {
			return []adapterConfigurationWarning{missingA2A}
		}
	case *A2AAdapter:
		if value != nil && strings.TrimSpace(value.BaseURL) == "" {
			return []adapterConfigurationWarning{missingA2A}
		}
	}
	return nil
}

// logAdapterConfigurationWarnings reports a missing required adapter setting at
// startup. It is diagnostic only: startup continues exactly as before.
func (node *Node) logAdapterConfigurationWarnings() {
	if node.Logger == nil {
		return
	}
	for _, warning := range adapterConfigurationWarnings(node.Adapter) {
		node.Logger.Printf(
			"openlinker agent node configuration warning (%s): %s is not set; every Run will fail until it is configured",
			warning.code, warning.variable,
		)
	}
}

func (node *Node) logIsolationLimitations() {
	adapter, ok := node.Adapter.(interface{ IsolationLimitations() []string })
	if !ok || node.Logger == nil {
		return
	}
	if limitations := adapter.IsolationLimitations(); len(limitations) > 0 {
		node.Logger.Printf("openlinker agent node isolation warning: the installed client cannot hide everything from the tasks it runs: %s. "+
			"Run this Node under a dedicated operating-system account, and keep secrets of other programs out of their start arguments, environment and service settings",
			strings.Join(limitations, "; "))
	}
}

func (node *Node) logUncheckedLogin() {
	adapter, ok := node.Adapter.(interface{ UncheckedLogin() string })
	if !ok || node.Logger == nil {
		return
	}
	if agent := adapter.UncheckedLogin(); agent != "" {
		node.Logger.Printf("openlinker agent node notice: the login of %s was not checked, because that could use its model account; if the login is missing, tasks fail with PROVIDER_AUTH_FAILED", agent)
	}
}
