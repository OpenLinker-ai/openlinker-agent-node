package agentnode

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/collabcallers"
)

const (
	acpAgentSetting       = "OPENLINKER_AGENT_NODE_ACP_AGENT"
	acpAgentFileSetting   = "OPENLINKER_AGENT_NODE_ACP_AGENT_FILE"
	acpModelSetting       = "OPENLINKER_AGENT_NODE_ACP_MODEL"
	acpBaseURLSetting     = "OPENLINKER_AGENT_NODE_ACP_BASE_URL"
	acpAPIKeyFileSetting  = "OPENLINKER_AGENT_NODE_ACP_API_KEY_FILE"
	acpMaxRequestsSetting = "OPENLINKER_AGENT_NODE_ACP_MAX_MODEL_REQUESTS"

	defaultMaxModelRequests = 1000
)

func acpAdapterFromEnv(get EnvLookup, authConcurrency string, authWaitEvent bool, callers invitedCallerPolicy, envAllowlist []string) (Adapter, error) {
	if authConcurrency != "" {
		return nil, errors.New("HOST_AUTH_CONCURRENCY requires native Codex or Claude isolation")
	}
	if authWaitEvent {
		return nil, errHostAuthWaitEventNeedsIsolation
	}
	if callers {
		return nil, errors.New(collabcallers.Env + " is not available for ACP agents")
	}
	for name, advice := range map[string]string{
		"OPENLINKER_AGENT_NODE_ACP_WEB_SEARCH":    "the agent itself decides about web search",
		"OPENLINKER_AGENT_NODE_ACP_ALLOWED_TOOLS": "choose its tools in the agent itself",
	} {
		if strings.TrimSpace(get(name)) != "" {
			return nil, fmt.Errorf("%s cannot be applied to an ACP agent; %s", name, advice)
		}
	}
	definition, err := agentDefinitionFromEnv(get)
	if err != nil {
		return nil, err
	}
	isolation, err := providerIsolationFromEnv(get, "acp", "", false, false)
	if err != nil {
		return nil, err
	}
	maxRequests, err := maxModelRequestsFromEnv(get, isolation.Enabled())
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(get(acpModelSetting))
	if _, err := definition.ModelArguments(model); err != nil {
		return nil, fmt.Errorf("%s: %w", acpModelSetting, err)
	}
	baseURL := strings.TrimSpace(get(acpBaseURLSetting))
	if baseURL != "" {
		if _, err := acpagent.ParseUpstream(baseURL); err != nil {
			return nil, fmt.Errorf("%s %w", acpBaseURLSetting, err)
		}
	}
	timeout, err := numberOption(get("OPENLINKER_AGENT_NODE_TIMEOUT_MS"), 30*60_000, "OPENLINKER_AGENT_NODE_TIMEOUT_MS")
	if err != nil {
		return nil, err
	}
	targets, err := parseJSONStringArray(get("OPENLINKER_AGENT_NODE_DELEGATION_TARGETS"), "OPENLINKER_AGENT_NODE_DELEGATION_TARGETS")
	if err != nil {
		return nil, err
	}
	config := agentexec.ProviderConfig{
		Provider: "acp", Version: AgentNodeVersion, ACPAgent: &definition, Bin: strings.TrimSpace(get("OPENLINKER_AGENT_NODE_ACP_BIN")),
		Model: model, ACPBaseURL: baseURL, ACPMaxModelRequests: maxRequests, SessionIsolation: isolation,
		Permission: strings.TrimSpace(get("OPENLINKER_AGENT_NODE_ACP_PERMISSION")), Timeout: time.Duration(timeout) * time.Millisecond,
		Workspace:    defaultString(get("OPENLINKER_AGENT_NODE_ACP_WORKSPACE"), mustGetwd()),
		SessionReuse: boolOption(get("OPENLINKER_AGENT_NODE_ACP_SESSION_REUSE"), isolation.Enabled()),
		SessionStore: get("OPENLINKER_AGENT_NODE_ACP_SESSION_STORE"), EnvAllowlist: envAllowlist,
		DelegationTargets: targets, DelegationProxyBin: get("OPENLINKER_AGENT_NODE_DELEGATION_PROXY_BIN"),
		DelegationBrokerRoot: get("OPENLINKER_AGENT_NODE_DELEGATION_BROKER_ROOT"),
	}
	if err := agentexec.ValidateAgentSettings(config); err != nil {
		return nil, err
	}
	return &NativeAdapter{Config: config, APIKeyFile: strings.TrimSpace(get(acpAPIKeyFileSetting))}, nil
}

func agentDefinitionFromEnv(get EnvLookup) (acpagent.Definition, error) {
	name, file := strings.TrimSpace(get(acpAgentSetting)), strings.TrimSpace(get(acpAgentFileSetting))
	switch {
	case name != "" && file != "":
		return acpagent.Definition{}, fmt.Errorf("%s and %s are mutually exclusive", acpAgentSetting, acpAgentFileSetting)
	case name != "":
		definition, err := acpagent.Builtin(name)
		if err != nil {
			return definition, fmt.Errorf("%s: %w", acpAgentSetting, err)
		}
		return definition, nil
	case file != "":
		definition, err := acpagent.Load(file)
		if err != nil {
			return definition, fmt.Errorf("%s: %w", acpAgentFileSetting, err)
		}
		return definition, nil
	}
	return acpagent.Definition{}, fmt.Errorf("the acp adapter needs an agent; set %s to one of %s, or %s to the absolute path of an agent definition",
		acpAgentSetting, strings.Join(acpagent.Names(), ", "), acpAgentFileSetting)
}

func maxModelRequestsFromEnv(get EnvLookup, isolated bool) (int64, error) {
	value := strings.TrimSpace(get(acpMaxRequestsSetting))
	if !isolated {
		if value != "" {
			return 0, fmt.Errorf("%s requires OPENLINKER_AGENT_NODE_SESSION_ISOLATION=native, because only isolated model requests pass through Agent Node", acpMaxRequestsSetting)
		}
		return 0, nil
	}
	limit, err := numberOption(value, defaultMaxModelRequests, acpMaxRequestsSetting)
	return int64(limit), err
}

func prepareAgentKey(config agentexec.ProviderConfig, path string) (agentexec.ProviderConfig, error) {
	if config.ACPAgent == nil {
		return config, nil
	}
	name, inherited := "", ""
	if access := config.ACPAgent.ModelAccess; access != nil {
		name = access.APIKeyEnv
		environment := config.Env
		if environment == nil {
			environment = os.Environ()
		}
		for _, entry := range environment {
			if value, found := strings.CutPrefix(entry, name+"="); found {
				inherited = strings.TrimSpace(value)
			}
		}
	}
	if path == "" {
		if config.SessionIsolation.Enabled() {
			config.ACPAPIKey = inherited
		}
		return config, nil
	}
	if inherited != "" {
		return config, fmt.Errorf("%s and %s are mutually exclusive", acpAPIKeyFileSetting, name)
	}
	var err error
	config.ACPAPIKey, err = readKeyFile(acpAPIKeyFileSetting, defaultString(name, "an environment variable"), path)
	return config, err
}
