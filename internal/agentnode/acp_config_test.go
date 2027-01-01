package agentnode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
)

const acpSetting = "OPENLINKER_AGENT_NODE_ACP_"

const customAgent = `{"id":"own-agent","name":"Own Agent","command":"own-agent","args":["--acp"],"model_args":["--model","{model}"],
"model_access":{"api_key_env":"OWN_AGENT_KEY","base_url_env":"OWN_AGENT_URL","upstream":"https://model.example","auth_header":"Authorization","auth_scheme":"Bearer",
"routes":[{"method":"POST","path":"/v1/messages"}]}}`

func loadedAgentConfig(t *testing.T, env Env) agentexec.ProviderConfig {
	t.Helper()
	node, err := NewFromEnvMap(env)
	if err != nil {
		t.Fatal(err)
	}
	adapter, ok := node.Adapter.(*NativeAdapter)
	if !ok {
		t.Fatalf("unexpected adapter %T", node.Adapter)
	}
	return adapter.Config
}

func definitionFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAnACPAgentIsSelectedByNameOrFile(t *testing.T) {
	env := defaultIsolationEnv(t, "acp")
	config := loadedAgentConfig(t, env)
	if config.Provider != "acp" || config.ACPAgent == nil || config.ACPAgent.ID != "gemini" || config.ACPAgent.ModelAccess.APIKeyEnv != "GEMINI_API_KEY" {
		t.Fatalf("built-in agent %+v", config.ACPAgent)
	}
	if !config.SessionIsolation.Enabled() || !config.SessionReuse || config.ACPMaxModelRequests != 1000 || config.Timeout != 30*time.Minute || config.Permission != "" || config.HostAuthConcurrency != "" {
		t.Fatalf("defaults %+v", config)
	}
	delete(env, "OPENLINKER_AGENT_NODE_ADAPTER")
	if inferred := loadedAgentConfig(t, env); inferred.ACPAgent.ID != "gemini" {
		t.Fatal("ACP_AGENT did not select the adapter")
	}
	delete(env, acpSetting+"AGENT")
	env[acpSetting+"AGENT_FILE"] = definitionFile(t, customAgent)
	for name, value := range map[string]string{
		"BIN": "/opt/own/agent", "MODEL": "large", "BASE_URL": "https://proxy.example/v2", "MAX_MODEL_REQUESTS": "7",
	} {
		env[acpSetting+name] = value
	}
	env["OPENLINKER_AGENT_NODE_TIMEOUT_MS"] = "60000"
	own := loadedAgentConfig(t, env)
	if own.ACPAgent.ID != "own-agent" || own.Bin != "/opt/own/agent" || own.Model != "large" || own.ACPBaseURL != "https://proxy.example/v2" || own.ACPMaxModelRequests != 7 || own.Timeout != time.Minute {
		t.Fatalf("own agent %+v", own)
	}
	env[acpSetting+"MAX_MODEL_REQUESTS"] = "0"
	if unlimited := loadedAgentConfig(t, env); unlimited.ACPMaxModelRequests != 0 {
		t.Fatal("zero did not turn the request limit off")
	}
	env["OPENLINKER_AGENT_NODE_HTTP_URL"] = "https://existing.example"
	if node, err := NewFromEnvMap(env); err != nil {
		t.Fatal(err)
	} else if _, http := node.Adapter.(HTTPAdapter); !http {
		t.Fatalf("an ACP setting changed an existing selection to %T", node.Adapter)
	}
}

func TestAnUnisolatedACPAgentIsAnExplicitChoice(t *testing.T) {
	env := defaultIsolationEnv(t, "acp")
	env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = "off"
	config := loadedAgentConfig(t, env)
	if config.SessionIsolation.Enabled() || config.SessionReuse || config.ACPMaxModelRequests != 0 || config.Permission != "" {
		t.Fatalf("defaults without isolation %+v", config)
	}
	workspace := t.TempDir()
	for name, value := range map[string]string{"WORKSPACE": workspace, "SESSION_REUSE": "true", "SESSION_STORE": workspace + "/map", "PERMISSION": "allow"} {
		env[acpSetting+name] = value
	}
	config = loadedAgentConfig(t, env)
	if config.Workspace != workspace || !config.SessionReuse || config.SessionStore != workspace+"/map" || config.Permission != "allow" {
		t.Fatalf("settings without isolation %+v", config)
	}
}

func TestACPSettingsThatCannotApplyAreRefused(t *testing.T) {
	for name, test := range map[string]struct {
		off    bool
		change Env
		want   string
	}{
		"no agent":                    {change: Env{acpSetting + "AGENT": ""}, want: "ACP_AGENT"},
		"two agents":                  {change: Env{acpSetting + "AGENT_FILE": "/private-path/agent.json"}, want: "ACP_AGENT_FILE"},
		"unknown agent":               {change: Env{acpSetting + "AGENT": "private-typo"}, want: "gemini"},
		"relative definition":         {change: Env{acpSetting + "AGENT": "", acpSetting + "AGENT_FILE": "private-path.json"}, want: "absolute path"},
		"missing definition":          {change: Env{acpSetting + "AGENT": "", acpSetting + "AGENT_FILE": "/private-path/agent.json"}, want: "ACP_AGENT_FILE"},
		"model address":               {change: Env{acpSetting + "BASE_URL": "http://private-host.example"}, want: "ACP_BASE_URL"},
		"model name":                  {change: Env{acpSetting + "MODEL": "private model"}, want: "ACP_MODEL"},
		"request limit":               {change: Env{acpSetting + "MAX_MODEL_REQUESTS": "private-many"}, want: "ACP_MAX_MODEL_REQUESTS"},
		"negative request limit":      {change: Env{acpSetting + "MAX_MODEL_REQUESTS": "-1"}, want: "ACP_MAX_MODEL_REQUESTS"},
		"permission in isolation":     {change: Env{acpSetting + "PERMISSION": "allow"}, want: "ACP_PERMISSION"},
		"login coordination":          {change: Env{"OPENLINKER_AGENT_NODE_HOST_AUTH_CONCURRENCY": "serial"}, want: "HOST_AUTH_CONCURRENCY"},
		"web search":                  {change: Env{acpSetting + "WEB_SEARCH": "true"}, want: "ACP_WEB_SEARCH"},
		"web search turned off":       {change: Env{acpSetting + "WEB_SEARCH": "false"}, want: "ACP_WEB_SEARCH"},
		"tool list":                   {change: Env{acpSetting + "ALLOWED_TOOLS": `["Read"]`}, want: "ACP_ALLOWED_TOOLS"},
		"web search in off mode":      {off: true, change: Env{acpSetting + "WEB_SEARCH": "true"}, want: "ACP_WEB_SEARCH"},
		"tool list in off mode":       {off: true, change: Env{acpSetting + "ALLOWED_TOOLS": "[]"}, want: "ACP_ALLOWED_TOOLS"},
		"network domains":             {change: Env{"OPENLINKER_AGENT_NODE_SESSION_NETWORK_DOMAINS": `["example.com"]`}, want: "SESSION_NETWORK_DOMAINS"},
		"session store in isolation":  {change: Env{acpSetting + "SESSION_STORE": "/private-path/map"}, want: "ACP_SESSION_STORE"},
		"delegation without tools":    {off: true, change: Env{"OPENLINKER_AGENT_NODE_DELEGATION_TARGETS": `["22222222-2222-4222-8222-222222222222"]`}, want: "ACP_PERMISSION=allow"},
		"unknown permission":          {off: true, change: Env{acpSetting + "PERMISSION": "private-maybe"}, want: "ACP_PERMISSION"},
		"request limit in off mode":   {off: true, change: Env{acpSetting + "MAX_MODEL_REQUESTS": "0"}, want: "ACP_MAX_MODEL_REQUESTS"},
		"login coordination off mode": {off: true, change: Env{"OPENLINKER_AGENT_NODE_HOST_AUTH_CONCURRENCY": "serial"}, want: "HOST_AUTH_CONCURRENCY"},
		"waiting for a login":         {change: Env{HostAuthWaitStatusEventEnvironment: "true"}, want: "HOST_AUTH_WAIT_STATUS_EVENT"},
		"waiting for a login in off":  {off: true, change: Env{HostAuthWaitStatusEventEnvironment: "true"}, want: "HOST_AUTH_WAIT_STATUS_EVENT"},
	} {
		t.Run(name, func(t *testing.T) {
			env := defaultIsolationEnv(t, "acp")
			if test.off {
				env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = "off"
			}
			if _, err := NewFromEnvMap(env); err != nil {
				t.Fatalf("the unchanged settings were refused: %v", err)
			}
			for name, value := range test.change {
				env[name] = value
			}
			node, err := NewFromEnvMap(env)
			if node != nil || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("accepted, or an unclear message: %v", err)
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatalf("the message repeats a configured value: %v", err)
			}
		})
	}
}

func TestTheACPModelKeyIsReadOnceFromOnePlace(t *testing.T) {
	const secret = "synthetic-model-key-must-stay-private"
	keyFile := func(content string, mode os.FileMode) string {
		path := filepath.Join(t.TempDir(), "private-key-path")
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, test := range map[string]struct {
		file        string
		environment string
		off         bool
		key, want   string
	}{
		"environment":            {environment: secret, key: secret},
		"file":                   {file: keyFile(secret+"\n", 0o600), key: secret},
		"both":                   {file: keyFile(secret, 0o600), environment: secret, want: "mutually exclusive"},
		"neither":                {want: "ACP_API_KEY_FILE or GEMINI_API_KEY"},
		"readable by others":     {file: keyFile(secret, 0o644), want: "private regular file"},
		"empty file":             {file: keyFile(" \n", 0o600), want: "private regular file"},
		"missing file":           {file: "/private-key-path/absent", want: "private regular file"},
		"several lines":          {file: keyFile(secret+"\nsecond", 0o600), want: "model key"},
		"off without a key":      {off: true},
		"off keeps the variable": {off: true, environment: secret},
		"off with a file":        {off: true, file: keyFile(secret, 0o600), key: secret},
	} {
		t.Run(name, func(t *testing.T) {
			env := defaultIsolationEnv(t, "acp")
			if test.file != "" {
				env[acpSetting+"API_KEY_FILE"] = test.file
			}
			if test.off {
				env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = "off"
			}
			node, err := NewFromEnvMap(env)
			if err != nil {
				t.Fatal(err)
			}
			adapter := node.Adapter.(*NativeAdapter)
			adapter.Config.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + env["HOME"], "GEMINI_API_KEY=" + test.environment}
			adapter.Config.Bin = filepath.Join(t.TempDir(), "absent")
			config, err := adapter.configuration()
			if err == nil {
				_, err = agentexec.NewProvider(config)
			}
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
			if err != nil {
				if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "private-key-path") {
					t.Fatalf("the message contains private data: %v", err)
				}
				if startErr := adapter.Preflight(t.Context()); startErr == nil || !strings.Contains(startErr.Error(), test.want) {
					t.Fatalf("startup reported %v", startErr)
				}
				return
			}
			if config.ACPAPIKey != test.key {
				t.Fatal("another key was selected")
			}
			if raw, err := json.Marshal(node.ConfigurationReport()); err != nil || strings.Contains(string(raw), secret) {
				t.Fatal("the report contains the key")
			}
		})
	}
}

func TestTheReportDescribesAnACPAgent(t *testing.T) {
	env := defaultIsolationEnv(t, "acp")
	report := func() string {
		t.Helper()
		node, err := NewFromEnvMap(env)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(node.ConfigurationReport())
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	env["OPENLINKER_AGENT_NODE_CAPACITY"] = "3"
	isolated := report()
	for _, want := range []string{`"provider":"acp"`, `"agent":"gemini"`, `"session_isolation":"native"`, `"session_reuse":true`, `"max_model_requests":1000`, `"session_limits":{`} {
		if !strings.Contains(isolated, want) {
			t.Errorf("missing %s in %s", want, isolated)
		}
	}
	for _, unwanted := range []string{"web_search", "host_auth", "serial", "native_isolation_disabled", "permission"} {
		if strings.Contains(isolated, unwanted) {
			t.Errorf("%s does not describe an isolated agent: %s", unwanted, isolated)
		}
	}
	env["OPENLINKER_AGENT_NODE_SESSION_ISOLATION"] = "off"
	off := report()
	for _, want := range []string{`"agent":"gemini"`, `"session_isolation":"off"`, `"permission":"reject"`, "native_isolation_disabled"} {
		if !strings.Contains(off, want) {
			t.Errorf("missing %s in %s", want, off)
		}
	}
	if strings.Contains(off, "max_model_requests") || strings.Contains(off, "session_limits") {
		t.Errorf("the report claims limits that do not apply: %s", off)
	}
	for _, provider := range []string{"codex", "claude"} {
		env := defaultIsolationEnv(t, provider)
		node, err := NewFromEnvMap(env)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(node.ConfigurationReport().Native)
		if !strings.HasPrefix(string(raw), `{"provider":"`+provider+`","web_search":true,"session_isolation":"native","session_reuse":true,"host_auth_concurrency":"serial","mock":false,`) {
			t.Errorf("the existing report changed: %s", raw)
		}
	}
}

func TestAnACPAgentReportsWhatItSupports(t *testing.T) {
	node, err := NewFromEnvMap(defaultIsolationEnv(t, "acp"))
	if err != nil {
		t.Fatal(err)
	}
	features := node.Adapter.(*NativeAdapter).RuntimeFeatures()
	if slices.ContainsFunc(features, func(feature string) bool { return strings.HasPrefix(feature, "skill_packages") }) {
		t.Fatalf("features %v", features)
	}
	if node.Helper != nil {
		t.Fatal("an ACP agent cannot use the local helper server")
	}
}
