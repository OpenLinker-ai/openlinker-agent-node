//go:build darwin || linux

package adapters

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAgentSettingsThatCannotBeHonoredAreRefused(t *testing.T) {
	service := newModelService(t, nil)
	for name, test := range map[string]struct {
		unisolated bool
		change     func(*ProviderConfig)
		want       string
	}{
		"no definition":             {false, func(c *ProviderConfig) { c.ACPAgent = nil }, "agent definition"},
		"invalid definition":        {false, func(c *ProviderConfig) { c.ACPAgent.Command = "agent --flag" }, "command"},
		"no model key":              {false, func(c *ProviderConfig) { c.ACPAPIKey = "" }, "model key"},
		"key with a line break":     {false, func(c *ProviderConfig) { c.ACPAPIKey = sellerModelKey + "\nsecond" }, "model key"},
		"no model access":           {false, func(c *ProviderConfig) { c.ACPAgent.ModelAccess = nil }, "model_access"},
		"model address":             {false, func(c *ProviderConfig) { c.ACPBaseURL = "http://model.example" }, "https"},
		"model name":                {false, func(c *ProviderConfig) { c.Model = "large; rm" }, "model name"},
		"model without argument":    {false, func(c *ProviderConfig) { c.Model, c.ACPAgent.ModelArgs = "large", nil }, "model_args"},
		"negative request limit":    {false, func(c *ProviderConfig) { c.ACPMaxModelRequests = -1 }, "ACP_MAX_MODEL_REQUESTS"},
		"network domains":           {false, func(c *ProviderConfig) { c.SessionIsolation.AllowedDomains = []string{"example.com"} }, "SESSION_NETWORK_DOMAINS"},
		"login coordination":        {false, func(c *ProviderConfig) { c.HostAuthConcurrency = "serial" }, "HOST_AUTH_CONCURRENCY"},
		"tool list":                 {false, func(c *ProviderConfig) { c.AllowedTools = []string{"Read"} }, "ALLOWED_TOOLS"},
		"web search":                {false, func(c *ProviderConfig) { c.WebSearch = true }, "WEB_SEARCH"},
		"permission in the sandbox": {false, func(c *ProviderConfig) { c.Permission = "reject" }, "ACP_PERMISSION"},
		"no session reuse":          {false, func(c *ProviderConfig) { c.SessionReuse = false }, "SESSION_REUSE"},
		"session store":             {false, func(c *ProviderConfig) { c.SessionStore = "/old/map" }, "SESSION_STORE"},
		"variables":                 {false, func(c *ProviderConfig) { c.EnvAllowlist = []string{"AWS_PROFILE"} }, "ENV_ALLOWLIST"},
		"delegation targets":        {false, func(c *ProviderConfig) { c.DelegationTargets = []string{"a"} }, "delegation"},
		"unknown permission":        {true, func(c *ProviderConfig) { c.Permission = "maybe" }, "ACP_PERMISSION"},
		"unisolated tool list":      {true, func(c *ProviderConfig) { c.AllowedTools = []string{"Read"} }, "ALLOWED_TOOLS"},
		"unisolated delegation":     {true, func(c *ProviderConfig) { c.DelegationTargets = []string{boundTool().TargetID} }, "ACP_PERMISSION=allow"},
		"unisolated web search":     {true, func(c *ProviderConfig) { c.WebSearch = true }, "WEB_SEARCH"},
		"unisolated request limit":  {true, func(c *ProviderConfig) { c.ACPMaxModelRequests = 5 }, "ACP_MAX_MODEL_REQUESTS"},
		"key without model access":  {true, func(c *ProviderConfig) { c.ACPAgent.ModelAccess = nil }, "model_access"},
		"address without model access": {true, func(c *ProviderConfig) {
			c.ACPAgent.ModelAccess, c.ACPAPIKey, c.ACPBaseURL = nil, "", "https://model.example"
		}, "model_access"},
	} {
		t.Run(name, func(t *testing.T) {
			config := fixtureAgentConfig(t, service.URL)
			if test.unisolated {
				config = unisolatedAgentConfig(t, service.URL)
			}
			if _, err := NewProvider(config); err != nil {
				t.Fatalf("the unchanged settings were refused: %v", err)
			}
			test.change(&config)
			if _, err := NewProvider(config); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("accepted, or an unclear message: %v", err)
			} else if strings.Contains(err.Error(), sellerModelKey) {
				t.Fatal("the message contains the model key")
			}
		})
	}
	config := unisolatedAgentConfig(t, service.URL)
	config.ACPAPIKey, config.ACPAgent.ModelAccess = "", nil
	if _, err := NewProvider(config); err != nil {
		t.Fatalf("an agent that uses its own login was refused: %v", err)
	}
	if _, err := NewProvider(ProviderConfig{Provider: "unknown"}); err == nil || !strings.Contains(err.Error(), "acp") {
		t.Fatalf("the supported providers are not named: %v", err)
	}
}

func checkedAgentConfig(t *testing.T, service string, arguments ...string) ProviderConfig {
	t.Helper()
	config := agentConfig(t, service, arguments...)
	if err := os.WriteFile(filepath.Join(environmentValue(config.Env, "HOME"), "private-notes"), []byte("seller"), 0o600); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestStartupCheckOpensASessionInTheSandbox(t *testing.T) {
	service := newModelService(t, nil)
	config := checkedAgentConfig(t, service.URL, "--tries-model")
	config.Model = "fixture-large"
	if err := CheckSessionIsolation(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	if version, err := CheckProviderCLI(t.Context(), config); err != nil || version != "1.4.2" {
		t.Fatalf("version %q: %v", version, err)
	}
	requireNoSessions(t, config)
	if requests := service.seen(); len(requests) != 0 {
		t.Fatalf("the check used the seller's model service: %+v", requests)
	}
}

func TestStartupCheckRefusesAnAgentThatCannotWork(t *testing.T) {
	shortenStartLimits(t, 2*time.Second)
	for name, test := range map[string]struct {
		arguments []string
		change    func(*ProviderConfig)
		want      []string
	}{
		"not signed in":   {[]string{"--needs-login"}, nil, []string{"Fixture Agent", "not signed in"}},
		"no session":      {[]string{"--hang", "session/new"}, nil, []string{"Fixture Agent", "finish starting within 2s"}},
		"never closes":    {[]string{"--hang", "session/close"}, nil, []string{"Fixture Agent", "close its session within 2s"}},
		"crash at close":  {[]string{"--crash", "session/close"}, nil, []string{"Fixture Agent", "fixture stopped on purpose"}},
		"refuses closing": {[]string{"--refuse", "session/close=-32603"}, nil, []string{"Fixture Agent", "refused on purpose"}},
		"answers twice":   {[]string{"--capabilities", "load", "--repeats", "ending"}, nil, []string{"Fixture Agent", "answered a request that was not waiting"}},
		"asks its model":  {[]string{"--needs-model"}, nil, []string{"Fixture Agent", "could not open and close a session without asking its model service"}},
		"crash":           {[]string{"--crash", "initialize"}, nil, []string{"Fixture Agent", "fixture stopped on purpose"}},
		"other protocol":  {[]string{"--protocol", "7"}, nil, []string{"Fixture Agent", "version 7"}},
		"old version":     {nil, func(c *ProviderConfig) { c.ACPAgent.MinimumVersion = "2.0.0" }, []string{"2.0.0 or newer", "1.4.2", "npm install -g fixture-agent"}},
		"unknown version": {nil, func(c *ProviderConfig) { c.ACPAgent.VersionArgs = []string{"--acp", "--protocol", "2"} }, []string{"1.4.0 or newer"}},
		"not installed":   {nil, func(c *ProviderConfig) { c.ACPAgent.Command = "absent-fixture-agent" }, []string{"absent-fixture-agent", "PATH", "npm install -g fixture-agent"}},
	} {
		for _, mode := range []string{"isolated", "unisolated"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				service, configure := newModelService(t, nil), checkedAgentConfig
				if mode == "unisolated" {
					configure = unisolatedAgentConfig
				}
				config := configure(t, service.URL, test.arguments...)
				if test.change != nil {
					test.change(&config)
				}
				var err error
				if mode == "isolated" {
					err = CheckSessionIsolation(t.Context(), config)
					requireNoSessions(t, config)
				} else {
					_, err = CheckProviderCLI(t.Context(), config)
				}
				if err == nil {
					t.Fatal("the check passed")
				}
				for _, want := range test.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("message misses %q: %v", want, err)
					}
				}
				if strings.Contains(err.Error(), sellerModelKey) {
					t.Error("the message contains the model key")
				}
				if mode == "isolated" && strings.Contains(err.Error(), hiddenFromAgent) {
					t.Errorf("the message blames a check that hides no more than an order does: %v", err)
				}
				if requests := service.seen(); len(requests) != 0 {
					t.Errorf("the check used the seller's model service: %+v", requests)
				}
			})
		}
	}
}

func TestStartupCheckAcceptsAnUnisolatedAgent(t *testing.T) {
	service := newModelService(t, nil)
	config := unisolatedAgentConfig(t, service.URL)
	if version, err := CheckProviderCLI(t.Context(), config); err != nil || version != "1.4.2" {
		t.Fatalf("version %q: %v", version, err)
	}
	if entries, err := os.ReadDir(config.Workspace); err != nil || len(entries) != 0 {
		t.Fatalf("the check left files in the seller's workspace: %v %v", entries, err)
	}
}

func signedInAgentConfig(t *testing.T, service string, arguments ...string) ProviderConfig {
	t.Helper()
	config := unisolatedAgentConfig(t, service, arguments...)
	directory := filepath.Join(environmentValue(config.Env, "HOME"), ".acp-agent")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "login"), []byte(service+" stored-login"), 0o600); err != nil {
		t.Fatal(err)
	}
	config.Env, config.EnvAllowlist = append(config.Env, "FIXTURE_LOGIN="+service+" passed-login"), []string{"FIXTURE_LOGIN"}
	return config
}

func TestAnOrderWithoutIsolationUsesTheSellersLogin(t *testing.T) {
	service := newModelService(t, nil)
	config := signedInAgentConfig(t, service.URL)
	config.ACPAPIKey = ""
	if output := deliver(t, config, instructed(isolationRun("login"), step{"say": "done"})); output["summary"] != "done" {
		t.Fatalf("result %v", output)
	}
	var used []string
	for _, request := range service.seen() {
		used = append(used, request.key)
	}
	if !slices.Equal(used, []string{"stored-login", "passed-login"}) {
		t.Fatalf("the agent signed in with %q", used)
	}
}

func TestTheStartupCheckSaysWhatItHidesFromTheAgent(t *testing.T) {
	service := newModelService(t, nil)
	shim := filepath.Join(t.TempDir(), "fixture-agent")
	script := "#!/bin/sh\n[ -f \"$HOME/.acp-agent/login\" ] || { echo \"no version is set for fixture-agent in $HOME\" >&2; exit 1; }\nexec " + shellQuote(fixtureAgent(t)) + " \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		bin, key, want string
		arguments      []string
	}{
		"version manager":          {shim, sellerModelKey, "report its version: no version is set for fixture-agent in ~", nil},
		"settings with a key":      {"", sellerModelKey, "open and close a session: the agent ended before it answered: fixture has no settings", []string{"--needs-home"}},
		"settings and own account": {"", "", "introduce itself: the agent ended before it answered: fixture has no settings", []string{"--needs-home"}},
	} {
		t.Run(name, func(t *testing.T) {
			config := signedInAgentConfig(t, service.URL, test.arguments...)
			config.Bin, config.ACPAPIKey = test.bin, test.key
			_, err := CheckProviderCLI(t.Context(), config)
			if err == nil {
				t.Fatal("the check passed")
			}
			for _, want := range []string{"Fixture Agent could not " + test.want, "hides your home directory and the variables of ENV_ALLOWLIST"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("message misses %q: %v", want, err)
				}
			}
			if output := deliver(t, config, instructed(isolationRun("start"), step{"say": "done"})); output["summary"] != "done" {
				t.Errorf("an order cannot start the agent either: %v", output)
			}
		})
	}
}

func TestTheStartupCheckHidesEveryHomeDirectory(t *testing.T) {
	hidden := withEmptyHome([]string{
		"PATH=/bin", "HOME=/seller", `USERPROFILE=C:\Users\seller`, "HOMEDRIVE=C:", `HOMEPATH=\Users\seller`,
		`APPDATA=C:\Users\seller\AppData\Roaming`, `LOCALAPPDATA=C:\Users\seller\AppData\Local`, "LANG=C",
	}, "/empty")
	if want := []string{"PATH=/bin", "LANG=C", "APPDATA=/empty", "HOME=/empty", "LOCALAPPDATA=/empty", "USERPROFILE=/empty"}; !slices.Equal(hidden, want) {
		t.Errorf("environment %q", hidden)
	}
	if hidden := withEmptyHome([]string{"PATH=/bin"}, "/empty"); !slices.Equal(hidden, []string{"PATH=/bin", "HOME=/empty"}) {
		t.Errorf("environment without a home directory %q", hidden)
	}
}

func TestTheStartupCheckNeverUsesTheSellersAccount(t *testing.T) {
	service := newModelService(t, nil)
	calls := func(log string) []string {
		raw, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		var methods []string
		for line := range strings.Lines(string(raw)) {
			var call struct{ Method string }
			if err := json.Unmarshal([]byte(line), &call); err != nil {
				t.Fatal(err)
			}
			methods = append(methods, call.Method)
		}
		return methods
	}
	for name, test := range map[string]struct {
		change    func(*ProviderConfig)
		opens     bool
		unchecked bool
	}{
		"key from the settings": {func(*ProviderConfig) {}, true, false},
		"key from the environment": {func(c *ProviderConfig) {
			c.ACPAPIKey, c.Env = "", append(c.Env, "FIXTURE_MODEL_KEY="+sellerModelKey, "FIXTURE_MODEL_URL="+service.URL)
		}, true, false},
		"own login":                         {func(c *ProviderConfig) { c.ACPAPIKey = "" }, false, true},
		"own login without a model address": {func(c *ProviderConfig) { c.ACPAPIKey, c.ACPAgent.ModelAccess = "", nil }, false, true},
	} {
		for _, asks := range []string{"", "--tries-model", "--needs-model"} {
			t.Run(name+"/"+asks, func(t *testing.T) {
				log, needsModel := filepath.Join(t.TempDir(), "rpc.log"), asks == "--needs-model"
				arguments := []string{"--log", log}
				if asks != "" {
					arguments = append(arguments, asks)
				}
				config := signedInAgentConfig(t, service.URL, arguments...)
				test.change(&config)
				if UsesUncheckedLogin(config) != test.unchecked {
					t.Fatalf("the login counts as unchecked: %t", !test.unchecked)
				}
				version, err := CheckProviderCLI(t.Context(), config)
				if refused := test.opens && needsModel; refused != (err != nil) || refused && !strings.Contains(err.Error(), "without asking its model service") || !refused && version != "1.4.2" {
					t.Fatalf("version %q: %v", version, err)
				}
				want := []string{"initialize"}
				if test.opens {
					want = append(want, "session/new")
				}
				if test.opens && !needsModel {
					want = append(want, "session/close")
				}
				if got := calls(log); !slices.Equal(got, want) {
					t.Errorf("the check asked the agent for %v, want %v", got, want)
				}
				if requests := service.seen(); len(requests) != 0 {
					t.Fatalf("the check used the seller's model account: %+v", requests)
				}
			})
		}
	}
	if UsesUncheckedLogin(ProviderConfig{Provider: "codex"}) || UsesUncheckedLogin(fixtureAgentConfig(t, service.URL)) {
		t.Error("another adapter or an isolated agent counts as unchecked")
	}
}

func TestOnlyTheStartupCheckReplacesTheModelAccess(t *testing.T) {
	config := unisolatedAgentConfig(t, "https://model.example")
	config.ACPBaseURL, config.Env = "https://proxy.example/v2", append(config.Env, "HTTPS_PROXY=http://proxy.example:3128", "NO_PROXY=intranet.example")
	environment := func(requests int64) []string {
		t.Helper()
		agent, err := prepareAgent(config, t.TempDir(), "check", requests)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(agent.close)
		return agent.environment
	}
	order, check := environment(0), environment(refuseModelRequests)
	for name, want := range map[string]string{"FIXTURE_MODEL_KEY": sellerModelKey, "FIXTURE_MODEL_URL": "https://proxy.example/v2", "NO_PROXY": "intranet.example"} {
		if got := environmentValue(order, name); got != want {
			t.Errorf("an order got %s = %q", name, got)
		}
	}
	if key := environmentValue(check, "FIXTURE_MODEL_KEY"); key == "" || strings.Contains(strings.Join(check, "\n"), sellerModelKey) {
		t.Errorf("the check got the model key %q", key)
	}
	if address := environmentValue(check, "FIXTURE_MODEL_URL"); !strings.HasPrefix(address, "http://127.0.0.1:") {
		t.Errorf("the check can ask the model service at %s", address)
	}
	if direct := environmentValue(check, "NO_PROXY"); direct != "intranet.example,127.0.0.1" {
		t.Errorf("the check sends its requests through a proxy: %q", direct)
	}
}

func TestAModelKeyIsPassedOnWithTheAddressOfItsService(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*ProviderConfig)
		want   string
	}{
		"key from the settings":        {func(*ProviderConfig) {}, "https://model.example"},
		"key from the environment":     {func(c *ProviderConfig) { c.ACPAPIKey, c.Env = "", append(c.Env, "FIXTURE_MODEL_KEY="+sellerModelKey) }, "https://model.example"},
		"address from the settings":    {func(c *ProviderConfig) { c.ACPBaseURL = "https://proxy.example/v2" }, "https://proxy.example/v2"},
		"address from the environment": {func(c *ProviderConfig) { c.Env = append(c.Env, "FIXTURE_MODEL_URL=https://other.example") }, "https://other.example"},
		"own login":                    {func(c *ProviderConfig) { c.ACPAPIKey = "" }, ""},
		"own login and an address":     {func(c *ProviderConfig) { c.ACPAPIKey, c.ACPBaseURL = "", "https://proxy.example" }, "https://proxy.example"},
	} {
		config := unisolatedAgentConfig(t, "https://model.example")
		test.change(&config)
		agent, err := prepareAgent(config, t.TempDir(), config.ACPAPIKey, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := environmentValue(agent.environment, "FIXTURE_MODEL_URL"); got != test.want {
			t.Errorf("%s: the agent asks its model at %q, want %q", name, got, test.want)
		}
	}
}

func TestAnUpdatedAgentPackageIsNoticed(t *testing.T) {
	service := newModelService(t, nil)
	config := agentConfig(t, service.URL)
	installation := filepath.Join(t.TempDir(), "node_modules", "fixture-agent")
	config.Bin = filepath.Join(installation, "agent")
	if err := os.MkdirAll(installation, 0o755); err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(fixtureAgent(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{"agent": program, "package.json": []byte(`{"version":"1.4.2"}`)} {
		if err := os.WriteFile(filepath.Join(installation, name), content, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := CheckSessionIsolation(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	checked, _ := checkedClients.print(checkKey(config))
	if err := os.WriteFile(filepath.Join(installation, "package.json"), []byte(`{"version":"1.4.3-next"}`), 0o700); err != nil {
		t.Fatal(err)
	}
	deliver(t, config, isolationRun("package"))
	if again, _ := checkedClients.print(checkKey(config)); checked.same(again) || again.digest == checked.digest || again.path != checked.path {
		t.Fatalf("the updated package was not checked again: %+v %+v", checked, again)
	}
}

func TestAgentsAreNotStartedFromPrivatePlaces(t *testing.T) {
	service := newModelService(t, nil)
	config := agentConfig(t, service.URL)
	private := filepath.Join(environmentValue(config.Env, "HOME"), ".ssh")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	granted := config
	granted.SessionIsolation.ReadPaths = []string{private}
	installed := config
	installed.Bin = filepath.Join(private, "agent")
	if err := os.WriteFile(installed.Bin, []byte("#!/bin/sh\necho acp-agent 1.4.2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	installation := filepath.Join(t.TempDir(), "node_modules", "fixture-agent")
	if err := os.MkdirAll(installation, 0o755); err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(fixtureAgent(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(filepath.Join(installation, "agent"), program, 0o700), os.WriteFile(filepath.Join(installation, "package.json"), []byte(`{"version":"1.4.2"}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	around, beside := config, config
	around.Bin, beside.Bin = filepath.Join(installation, "agent"), filepath.Join(installation, "agent")
	around.SessionIsolation.DataDir, beside.SessionIsolation.DataDir = filepath.Join(installation, "state"), filepath.Dir(filepath.Dir(installation))
	if err := CheckSessionIsolation(t.Context(), beside); err != nil {
		t.Errorf("an agent inside of the data directory was refused: %v", err)
	}
	for name, unsafe := range map[string]ProviderConfig{"granted path": granted, "program location": installed, "program around the data directory": around} {
		if err := CheckSessionIsolation(t.Context(), unsafe); err == nil || !strings.Contains(err.Error(), "session") && !strings.Contains(err.Error(), "the data directory of the Node") {
			t.Errorf("%s: the check passed: %v", name, err)
		}
		if result, err := runAgent(t, unsafe, isolationRun("unsafe")); err == nil {
			t.Errorf("%s: the task was started: %+v", name, result)
		}
	}
}
