package agentnode

import (
	"fmt"
	"os"
	"strings"
	"time"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/collabcallers"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/imageinput"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type EnvLookup func(string) string

const (
	DataDirEnvironment                 = "OPENLINKER_AGENT_NODE_DATA_DIR"
	HostAuthWaitStatusEventEnvironment = "OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT"
)

func NewFromEnv() (*Node, error) {
	return NewFromLookup(os.Getenv)
}

func NewFromLookup(get EnvLookup) (*Node, error) {
	adapterMode := get("OPENLINKER_AGENT_NODE_ADAPTER")
	if adapterMode == "" {
		adapterMode = inferAdapterMode(get)
	}
	adapter, err := adapterFromEnv(get, adapterMode)
	if err != nil {
		return nil, err
	}
	helper, err := helperFromEnv(get, adapterMode)
	if err != nil {
		return nil, err
	}
	adapter, err = configureArtifactSource(get, adapter, helper)
	if err != nil {
		return nil, err
	}
	if err := configureProtectedAdapter(get, adapter); err != nil {
		return nil, err
	}
	publicA2A, err := publicA2AFromEnv(get)
	if err != nil {
		return nil, err
	}
	capacity, err := numberOption(get("OPENLINKER_AGENT_NODE_CAPACITY"), int(openlinker.RuntimeWorkerDefaultCapacity), "OPENLINKER_AGENT_NODE_CAPACITY")
	if err != nil {
		return nil, err
	}
	claimWait, err := numberOption(get("OPENLINKER_AGENT_NODE_CLAIM_WAIT_SECONDS"), int(openlinker.RuntimeWorkerDefaultClaimWait/time.Second), "OPENLINKER_AGENT_NODE_CLAIM_WAIT_SECONDS")
	if err != nil {
		return nil, err
	}
	commandWait, err := numberOption(get("OPENLINKER_AGENT_NODE_COMMAND_WAIT_SECONDS"), int(openlinker.RuntimeWorkerDefaultCommandWait/time.Second), "OPENLINKER_AGENT_NODE_COMMAND_WAIT_SECONDS")
	if err != nil {
		return nil, err
	}
	heartbeat, err := numberOption(get("OPENLINKER_AGENT_NODE_HEARTBEAT_SECONDS"), int(openlinker.RuntimeWorkerDefaultHeartbeatInterval/time.Second), "OPENLINKER_AGENT_NODE_HEARTBEAT_SECONDS")
	if err != nil {
		return nil, err
	}
	retryMinMS, err := numberOption(get("OPENLINKER_AGENT_NODE_RETRY_MIN_MS"), int(openlinker.RuntimeWorkerDefaultRetryMinimum/time.Millisecond), "OPENLINKER_AGENT_NODE_RETRY_MIN_MS")
	if err != nil {
		return nil, err
	}
	retryMaxMS, err := numberOption(get("OPENLINKER_AGENT_NODE_RETRY_MAX_MS"), int(openlinker.RuntimeWorkerDefaultRetryMaximum/time.Millisecond), "OPENLINKER_AGENT_NODE_RETRY_MAX_MS")
	if err != nil {
		return nil, err
	}
	token, err := AgentTokenFromEnv(get)
	if err != nil {
		return nil, err
	}
	return &Node{
		OpenLinkerURL:     strings.TrimSpace(get("OPENLINKER_URL")),
		RuntimeURL:        strings.TrimSpace(get("OPENLINKER_RUNTIME_URL")),
		Transport:         strings.ToLower(strings.TrimSpace(defaultString(get("OPENLINKER_AGENT_NODE_TRANSPORT"), string(openlinker.RuntimeTransportAuto)))),
		NodeID:            strings.TrimSpace(get("OPENLINKER_NODE_ID")),
		AgentID:           strings.TrimSpace(get("OPENLINKER_AGENT_ID")),
		AgentToken:        token,
		DataDir:           strings.TrimSpace(get(DataDirEnvironment)),
		MTLSCertFile:      strings.TrimSpace(get("OPENLINKER_AGENT_NODE_MTLS_CERT_FILE")),
		MTLSKeyFile:       strings.TrimSpace(get("OPENLINKER_AGENT_NODE_MTLS_KEY_FILE")),
		MTLSCAFile:        strings.TrimSpace(get("OPENLINKER_AGENT_NODE_MTLS_CA_FILE")),
		MTLSServerName:    strings.TrimSpace(get("OPENLINKER_AGENT_NODE_MTLS_SERVER_NAME")),
		Capacity:          int64(capacity),
		ClaimWait:         time.Duration(claimWait) * time.Second,
		CommandWait:       time.Duration(commandWait) * time.Second,
		HeartbeatInterval: time.Duration(heartbeat) * time.Second,
		RetryMinimum:      time.Duration(retryMinMS) * time.Millisecond,
		RetryMaximum:      time.Duration(retryMaxMS) * time.Millisecond,
		Adapter:           adapter,
		Helper:            helper,
		PublicA2A:         publicA2A,
	}, nil
}

func adapterFromEnv(get EnvLookup, mode string) (Adapter, error) {
	accept, err := collabcallers.FromEnv(get)
	if err != nil {
		return nil, err
	}
	callers := invitedCallerPolicy(accept)
	timeout, err := numberOption(get("OPENLINKER_AGENT_NODE_TIMEOUT_MS"), 15*60_000, "OPENLINKER_AGENT_NODE_TIMEOUT_MS")
	if err != nil {
		return nil, err
	}
	// Each case parses isolation: only Codex/Claude apply the native default.
	authConcurrency := get("OPENLINKER_AGENT_NODE_HOST_AUTH_CONCURRENCY")
	if authConcurrency != "" && authConcurrency != "serial" && authConcurrency != "client-managed" {
		return nil, fmt.Errorf("HOST_AUTH_CONCURRENCY must be serial or client-managed")
	}
	authWaitEvent, err := strictBoolOption(get, HostAuthWaitStatusEventEnvironment, false)
	if err != nil {
		return nil, err
	}
	envAllowlist := parseCommaList(get("OPENLINKER_AGENT_NODE_ENV_ALLOWLIST"))
	switch mode {
	case "http", "openclaw":
		if err := unisolatedAdapterOptions(get, authConcurrency, authWaitEvent); err != nil {
			return nil, err
		}
		headers, err := parseJSONMap(get("OPENLINKER_AGENT_NODE_HTTP_HEADERS"), "OPENLINKER_AGENT_NODE_HTTP_HEADERS")
		if err != nil {
			return nil, err
		}
		return HTTPAdapter{
			invitedCallerPolicy: callers,
			URL:                 get("OPENLINKER_AGENT_NODE_HTTP_URL"),
			Headers:             headers,
			Timeout:             time.Duration(timeout) * time.Millisecond,
		}, nil
	case "a2a":
		if err := unisolatedAdapterOptions(get, authConcurrency, authWaitEvent); err != nil {
			return nil, err
		}
		headers, err := parseJSONMap(get("OPENLINKER_AGENT_NODE_A2A_HEADERS"), "OPENLINKER_AGENT_NODE_A2A_HEADERS")
		if err != nil {
			return nil, err
		}
		modes, err := parseJSONStringArray(get("OPENLINKER_AGENT_NODE_A2A_ACCEPTED_OUTPUT_MODES"), "OPENLINKER_AGENT_NODE_A2A_ACCEPTED_OUTPUT_MODES")
		if err != nil {
			return nil, err
		}
		return A2AAdapter{
			invitedCallerPolicy: callers,
			BaseURL:             get("OPENLINKER_AGENT_NODE_A2A_BASE_URL"),
			Token:               get("OPENLINKER_UPSTREAM_A2A_TOKEN"),
			Headers:             headers,
			Method:              openlinker.NormalizeA2AJSONRPCMethodForDialect(defaultString(get("OPENLINKER_AGENT_NODE_A2A_METHOD"), openlinker.A2AMethodMessageSend), defaultString(get("OPENLINKER_AGENT_NODE_A2A_DIALECT"), get("OPENLINKER_AGENT_NODE_A2A_METHOD_DIALECT"))),
			AcceptedOutputModes: modes,
			ProtocolVersion:     get("OPENLINKER_AGENT_NODE_A2A_PROTOCOL_VERSION"),
			Dialect:             openlinker.NormalizeA2ADialect(defaultString(get("OPENLINKER_AGENT_NODE_A2A_DIALECT"), get("OPENLINKER_AGENT_NODE_A2A_METHOD_DIALECT"))),
			Timeout:             time.Duration(timeout) * time.Millisecond,
		}, nil
	case "command":
		if err := unisolatedAdapterOptions(get, authConcurrency, authWaitEvent); err != nil {
			return nil, err
		}
		args, err := parseJSONStringArray(get("OPENLINKER_AGENT_NODE_ARGS"), "OPENLINKER_AGENT_NODE_ARGS")
		if err != nil {
			return nil, err
		}
		cwd := get("OPENLINKER_AGENT_NODE_CWD")
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		return CommandAdapter{
			invitedCallerPolicy: callers,
			Command:             get("OPENLINKER_AGENT_NODE_COMMAND"),
			Args:                args,
			CWD:                 cwd,
			EnvAllowlist:        envAllowlist,
			Timeout:             time.Duration(timeout) * time.Millisecond,
		}, nil
	case "claude":
		isolation, err := providerIsolationFromEnv(get, "claude", authConcurrency, authWaitEvent, callers)
		if err != nil {
			return nil, err
		}
		baseURL := get("OPENLINKER_AGENT_NODE_CLAUDE_BASE_URL")
		if baseURL != "" {
			if err := agentexec.ValidateModelEndpoint(baseURL); err != nil {
				return nil, err
			}
		}
		nativeTimeout, err := numberOption(get("OPENLINKER_AGENT_NODE_TIMEOUT_MS"), 30*60_000, "OPENLINKER_AGENT_NODE_TIMEOUT_MS")
		if err != nil {
			return nil, err
		}
		webSearch, err := nativeWebSearchFromEnv(get, "claude")
		if err != nil {
			return nil, err
		}
		allowed, err := parseJSONStringArray(get("OPENLINKER_AGENT_NODE_CLAUDE_ALLOWED_TOOLS"), "OPENLINKER_AGENT_NODE_CLAUDE_ALLOWED_TOOLS")
		if err != nil {
			return nil, err
		}
		targets, err := parseJSONStringArray(get("OPENLINKER_AGENT_NODE_DELEGATION_TARGETS"), "OPENLINKER_AGENT_NODE_DELEGATION_TARGETS")
		if err != nil {
			return nil, err
		}
		return &NativeAdapter{invitedCallerPolicy: callers, Config: agentexec.ProviderConfig{
			SessionIsolation:        isolation,
			HostAuthConcurrency:     authConcurrency,
			HostAuthWaitStatusEvent: authWaitEvent,
			Provider:                "claude", Bin: defaultString(get("OPENLINKER_AGENT_NODE_CLAUDE_BIN"), "claude"),
			ClaudeBaseURL: baseURL,
			Workspace:     defaultString(get("OPENLINKER_AGENT_NODE_CLAUDE_WORKSPACE"), mustGetwd()),
			Model:         get("OPENLINKER_AGENT_NODE_CLAUDE_MODEL"),
			Permission:    defaultString(get("OPENLINKER_AGENT_NODE_CLAUDE_PERMISSION"), "dontAsk"),
			WebSearch:     webSearch,
			AllowedTools:  allowed, Timeout: time.Duration(nativeTimeout) * time.Millisecond,
			SessionReuse: boolOption(get("OPENLINKER_AGENT_NODE_CLAUDE_SESSION_REUSE"), isolation.Enabled()),
			SessionStore: get("OPENLINKER_AGENT_NODE_CLAUDE_SESSION_STORE"), EnvAllowlist: envAllowlist,
			DelegationTargets: targets, DelegationProxyBin: get("OPENLINKER_AGENT_NODE_DELEGATION_PROXY_BIN"),
			DelegationBrokerRoot: get("OPENLINKER_AGENT_NODE_DELEGATION_BROKER_ROOT"),
		}}, nil
	case "codex":
		isolation, err := providerIsolationFromEnv(get, "codex", authConcurrency, authWaitEvent, callers)
		if err != nil {
			return nil, err
		}
		webSearch, err := nativeWebSearchFromEnv(get, "codex")
		if err != nil {
			return nil, err
		}
		continueOnMaxMessages, err := strictBoolOption(get, "OPENLINKER_AGENT_NODE_CODEX_CONTINUE_ON_MAX_MESSAGES", false)
		if err != nil {
			return nil, err
		}
		imageInput, err := strictBoolOption(get, "OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT", true)
		if err != nil {
			return nil, err
		}
		fileInput, err := strictBoolOption(get, "OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT", true)
		if err != nil {
			return nil, err
		}
		imageInputDoH := strings.TrimSpace(get("OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_DOH_URL"))
		if imageInputDoH != "" {
			if !imageInput && !fileInput {
				return nil, fmt.Errorf("OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_DOH_URL requires OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT=true or OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT=true")
			}
			if _, _, err := imageinput.ValidateDoHURL(imageInputDoH); err != nil {
				return nil, fmt.Errorf("OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_DOH_URL must be https://<public IP>/<path> on port 443")
			}
		}
		imageTrustedSources, err := parseJSONStringArray(get("OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_SOURCES"), "OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_SOURCES")
		if err != nil {
			return nil, err
		}
		imageTrustedOnly, err := strictBoolOption(get, "OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_ONLY", false)
		if err != nil {
			return nil, err
		}
		imageCAFile := strings.TrimSpace(get("OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_CA_FILE"))
		if !imageInput && !fileInput && (len(imageTrustedSources) != 0 || imageTrustedOnly || imageCAFile != "") {
			return nil, fmt.Errorf("OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_SOURCES, _TRUSTED_ONLY and _CA_FILE require OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT=true or OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT=true")
		}
		if imageTrustedOnly && len(imageTrustedSources) == 0 {
			return nil, fmt.Errorf("OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_ONLY requires OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_SOURCES")
		}
		for _, source := range imageTrustedSources {
			if _, err := imageinput.ParseOrigin(source); err != nil {
				return nil, fmt.Errorf("OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_SOURCES entries must be http(s)://host[:port]")
			}
		}
		baseURL := get("OPENLINKER_AGENT_NODE_CODEX_BASE_URL")
		if baseURL != "" {
			if err := agentexec.ValidateModelEndpoint(baseURL); err != nil {
				return nil, err
			}
		}
		targets, err := parseJSONStringArray(get("OPENLINKER_AGENT_NODE_DELEGATION_TARGETS"), "OPENLINKER_AGENT_NODE_DELEGATION_TARGETS")
		if err != nil {
			return nil, err
		}
		codexTimeout, err := numberOption(get("OPENLINKER_AGENT_NODE_TIMEOUT_MS"), 30*60_000, "OPENLINKER_AGENT_NODE_TIMEOUT_MS")
		if err != nil {
			return nil, err
		}
		return &CodexAdapter{
			invitedCallerPolicy:     callers,
			SessionIsolation:        isolation,
			HostAuthConcurrency:     authConcurrency,
			HostAuthWaitStatusEvent: authWaitEvent,
			DelegationTargets:       targets, DelegationProxyBin: get("OPENLINKER_AGENT_NODE_DELEGATION_PROXY_BIN"),
			DelegationBrokerRoot: get("OPENLINKER_AGENT_NODE_DELEGATION_BROKER_ROOT"),
			CodexBin:             defaultString(get("OPENLINKER_AGENT_NODE_CODEX_BIN"), "codex"),
			BaseURL:              baseURL,
			Workspace:            defaultString(get("OPENLINKER_AGENT_NODE_CODEX_WORKSPACE"), mustGetwd()),
			Sandbox:              defaultString(get("OPENLINKER_AGENT_NODE_CODEX_SANDBOX"), "read-only"),
			Approval:             defaultString(get("OPENLINKER_AGENT_NODE_CODEX_APPROVAL"), "never"),
			Model:                get("OPENLINKER_AGENT_NODE_CODEX_MODEL"),
			WebSearch:            webSearch,
			ImageInput:           imageInput,
			FileInput:            fileInput,
			ImageInputDoH:        imageInputDoH,
			ImageTrustedSources:  imageTrustedSources,
			ImageTrustedOnly:     imageTrustedOnly,
			ImageCAFile:          imageCAFile,
			Timeout:              time.Duration(codexTimeout) * time.Millisecond,
			MockResponse:         get("OPENLINKER_AGENT_NODE_CODEX_MOCK_RESPONSE"),
			SessionReuse:         boolOption(get("OPENLINKER_AGENT_NODE_CODEX_SESSION_REUSE"), isolation.Enabled()),
			SessionStore:         get("OPENLINKER_AGENT_NODE_CODEX_SESSION_STORE"),
			EnvAllowlist:         envAllowlist, ContinueOnMaxMessages: continueOnMaxMessages,
		}, nil
	case "acp":
		return acpAdapterFromEnv(get, authConcurrency, authWaitEvent, callers, envAllowlist)
	case "module":
		return nil, fmt.Errorf("module adapter is not supported by the Go agent node; use http, command, openclaw, a2a, codex, claude, or acp")
	default:
		return nil, fmt.Errorf("unsupported OPENLINKER_AGENT_NODE_ADAPTER=%s", mode)
	}
}

// Unlike legacy boolOption, explicit tool-policy opt-ins reject typos before
// constructing a Worker or starting a provider, without echoing the raw value.
func nativeWebSearchFromEnv(get EnvLookup, provider string) (bool, error) {
	name := "OPENLINKER_AGENT_NODE_" + strings.ToUpper(provider) + "_WEB_SEARCH"
	// Unset means on: native search is part of the default toolset. An explicit
	// false still turns it off, and typos still fail instead of guessing.
	switch strings.ToLower(strings.TrimSpace(get(name))) {
	case "0", "false", "no", "off":
		return false, nil
	case "", "1", "true", "yes", "on":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be a boolean", name)
	}
}

// strictBoolOption rejects typos without echoing the raw value.
func strictBoolOption(get EnvLookup, name string, fallback bool) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(get(name))) {
	case "":
		return fallback, nil
	case "0", "false", "no", "off":
		return false, nil
	case "1", "true", "yes", "on":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be a boolean", name)
	}
}

func helperFromEnv(get EnvLookup, adapterMode string) (*LocalHelperServer, error) {
	mode := strings.ToLower(defaultString(get("OPENLINKER_AGENT_NODE_HELPER"), "auto"))
	enabled := false
	switch mode {
	case "auto":
		enabled = adapterMode == "http" || adapterMode == "openclaw" || adapterMode == "command"
	case "1", "true", "yes", "on":
		enabled = true
	case "0", "false", "no", "off":
		enabled = false
	default:
		return nil, fmt.Errorf("invalid OPENLINKER_AGENT_NODE_HELPER=%s; use auto, true, or false", mode)
	}
	if !enabled {
		return nil, nil
	}
	port, err := numberOption(get("OPENLINKER_AGENT_NODE_HELPER_PORT"), 0, "OPENLINKER_AGENT_NODE_HELPER_PORT")
	if err != nil {
		return nil, err
	}
	return &LocalHelperServer{
		Host: defaultString(get("OPENLINKER_AGENT_NODE_HELPER_HOST"), "127.0.0.1"),
		Port: port,
	}, nil
}

func publicA2AFromEnv(get EnvLookup) (*PublicA2AServer, error) {
	if !boolOption(get("OPENLINKER_AGENT_NODE_PUBLIC_A2A"), false) {
		return nil, nil
	}
	port, err := numberOption(get("OPENLINKER_AGENT_NODE_PUBLIC_A2A_PORT"), 0, "OPENLINKER_AGENT_NODE_PUBLIC_A2A_PORT")
	if err != nil {
		return nil, err
	}
	return &PublicA2AServer{
		Host:        defaultString(get("OPENLINKER_AGENT_NODE_PUBLIC_A2A_HOST"), "127.0.0.1"),
		Port:        port,
		Slug:        defaultString(get("OPENLINKER_AGENT_NODE_PUBLIC_A2A_SLUG"), "agent-node"),
		Name:        defaultString(get("OPENLINKER_AGENT_NODE_PUBLIC_A2A_NAME"), "OpenLinker Agent Node"),
		Description: get("OPENLINKER_AGENT_NODE_PUBLIC_A2A_DESCRIPTION"),
		Token:       get("OPENLINKER_PUBLIC_A2A_TOKEN"),
	}, nil
}

func inferAdapterMode(get EnvLookup) string {
	if get("OPENLINKER_AGENT_NODE_HTTP_URL") != "" {
		return "http"
	}
	if get("OPENLINKER_AGENT_NODE_A2A_BASE_URL") != "" {
		return "a2a"
	}
	if get("OPENLINKER_AGENT_NODE_COMMAND") != "" {
		return "command"
	}
	if get("OPENLINKER_AGENT_NODE_CODEX_WORKSPACE") != "" || get("OPENLINKER_AGENT_NODE_CODEX_BIN") != "" {
		return "codex"
	}
	if get(acpAgentSetting) != "" || get(acpAgentFileSetting) != "" {
		return "acp"
	}
	return "http"
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func parseCommaList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func mustGetwd() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}
