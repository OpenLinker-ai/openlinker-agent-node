//go:build darwin || linux

package adapters

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const gatewayKeySetting = `"model_providers.openlinker_proxy.experimental_bearer_token":`

func readFixtureLog(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestIsolatedCodexReceivesItsGatewayKeyOutsideItsEnvironment(t *testing.T) {
	for _, test := range []struct {
		name, key string
		isolated  bool
	}{
		{"isolated", "synthetic-gateway-key", true},
		{"isolated without a key", "", true},
		{"unisolated", "synthetic-gateway-key", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, client := newCheckedClient(t, "codex", "confined")
			config.CodexBaseURL = "https://gateway.example/v1"
			config.Env = replaceEnvironment(config.Env, map[string]string{"CODEX_API_KEY": test.key})
			if !test.isolated {
				config.SessionIsolation.Mode, config.SessionIsolation.Root = "", ""
				config.Workspace, config.SessionStore = t.TempDir(), filepath.Join(t.TempDir(), "sessions.json")
			}
			provider, err := NewProvider(config)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if result, err := provider.Run(context.Background(), isolationRun("gateway")); err != nil || result.Error != nil {
					t.Fatalf("run = %v %+v", err, result)
				}
			}
			environment := readFixtureLog(t, client.log+".client-env")
			arguments := readFixtureLog(t, client.path+".fixture.trace.args")
			var threads []string
			for line := range strings.Lines(readFixtureLog(t, client.path+".fixture.trace.requests")) {
				if strings.HasSuffix(line, " thread/start\n") || strings.HasSuffix(line, " thread/resume\n") {
					threads = append(threads, line)
				}
			}
			if len(threads) != 2 || !strings.HasSuffix(threads[1], " thread/resume\n") {
				t.Fatalf("expected a new and a resumed thread, got %q", threads)
			}
			outside := test.isolated && test.key != ""
			if test.key != "" && strings.Contains(environment, test.key) == outside {
				t.Fatalf("key in the client's environment = %v", !outside)
			}
			if strings.Contains(arguments, `env_key="CODEX_API_KEY"`) == outside || strings.Contains(arguments, "synthetic-gateway-key") {
				t.Fatalf("unexpected launch arguments: %s", arguments)
			}
			for _, thread := range threads {
				if strings.Contains(thread, gatewayKeySetting+jsonString(test.key)) != outside || !outside && strings.Contains(thread, gatewayKeySetting) {
					t.Fatalf("unexpected thread request: %s", thread)
				}
			}
		})
	}
}

func TestCodexKeysReachItsEnvironmentOnlyWhereItIsHidden(t *testing.T) {
	for _, test := range []struct {
		system  string
		gateway bool
		want    []string
	}{
		{"linux", false, []string{"CODEX_API_KEY", "OPENAI_API_KEY"}}, {"linux", true, []string{"OPENAI_API_KEY"}},
		{"darwin", false, nil}, {"darwin", true, nil},
	} {
		if got := codexKeyVariables(test.system, test.gateway); !slices.Equal(got, test.want) {
			t.Errorf("%+v: %v", test, got)
		}
	}
	config := isolationConfig(t, "codex")
	config.Env = append(config.Env, "OPENAI_API_KEY=other-fixture-key")
	environment, err := nativeClientEnvironment(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"CODEX_API_KEY", "OPENAI_API_KEY"} {
		if passed := environmentValue(environment, name) != ""; passed != slices.Contains(codexKeyVariables(runtime.GOOS, false), name) {
			t.Errorf("%s passed to the client: %v", name, passed)
		}
	}
	for key, accepted := range map[string]bool{"one-line": true, "two\nlines": false, "carriage\rreturn": false} {
		gateway := isolationConfig(t, "codex")
		gateway.CodexBaseURL = "https://gateway.example/v1"
		gateway.Env = replaceEnvironment(gateway.Env, map[string]string{"CODEX_API_KEY": key})
		if prepared, err := withNativeClientEnvironment(gateway); (err == nil) != accepted || accepted && prepared.codexGatewayKey != key || err != nil && strings.Contains(err.Error(), key) {
			t.Errorf("gateway key %q: %v", key, err)
		}
	}
}

func TestStartupCheckRefusesACodexConfigurationThatNeedsAWithheldKey(t *testing.T) {
	const router = `{"config":{"model_provider":"router","model_providers":{"router":{"env_key":"OPENAI_API_KEY"},"idle":{"env_key":"CODEX_API_KEY"}}}}`
	for _, test := range []struct {
		name, variable, settings, gateway string
		refused, asked                    bool
	}{
		{name: "key in the environment", variable: "OPENAI_API_KEY", settings: router, refused: true, asked: true},
		{name: "key in a header", variable: "CODEX_API_KEY", settings: `{"config":{"model_provider":"router","model_providers":{"router":{"env_http_headers":{"X-Key":"CODEX_API_KEY"}}}}}`, refused: true, asked: true},
		{name: "another variable", variable: "CODEX_API_KEY", settings: router, asked: true},
		{name: "built-in provider", variable: "OPENAI_API_KEY", settings: `{"config":{"model_provider":null,"model_providers":null}}`, asked: true},
		{name: "no key", settings: router},
		{name: "explicit gateway", variable: "OPENAI_API_KEY", settings: router, gateway: "https://gateway.example/v1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, client := newCheckedClient(t, "codex", "confined")
			config.CodexBaseURL = test.gateway
			config.Env = replaceEnvironment(config.Env, map[string]string{"CODEX_API_KEY": "", "OPENAI_API_KEY": ""})
			if test.variable != "" {
				config.Env = replaceEnvironment(config.Env, map[string]string{test.variable: "synthetic-withheld-key"})
			}
			if err := os.WriteFile(client.path+".fixture.config", []byte(test.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			err := CheckSessionIsolation(context.Background(), config)
			withheld := runtime.GOOS == "darwin"
			if (err != nil) != (test.refused && withheld) {
				t.Fatalf("check = %v", err)
			}
			if err != nil {
				for _, want := range []string{test.variable, "router", "OPENLINKER_AGENT_NODE_CODEX_BASE_URL", "codex login --with-api-key"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("missing %q in %v", want, err)
					}
				}
				if strings.Contains(err.Error(), "synthetic-withheld-key") {
					t.Error("the message contains the key")
				}
			}
			requests, _ := os.ReadFile(client.path + ".fixture.trace.requests")
			if asked := strings.Contains(string(requests), "config/read"); asked != (test.asked && withheld) {
				t.Fatalf("asked Codex for its configuration = %v", asked)
			}
			requireNoSessions(t, config)
		})
	}
}

func TestStartupCheckReportsAProxyPasswordThatCodexCannotHide(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only Codex on macOS is accepted although commands can see other programs")
	}
	for _, test := range []struct {
		mode, proxy string
		visible     bool
	}{
		{"shares-programs", "http://seller:synthetic-proxy-password@proxy.example:3128", true},
		{"shares-programs", "http://proxy.example:3128", false},
		{"shares-programs", "", false},
		{"confined", "http://seller:synthetic-proxy-password@proxy.example:3128", false},
	} {
		config, _ := newCheckedClient(t, "codex", test.mode)
		config.Env = append(config.Env, "HTTPS_PROXY="+test.proxy)
		limitations, err := VerifySessionIsolation(context.Background(), config)
		if err != nil {
			t.Fatal(err)
		}
		report := strings.Join(limitations, "\n")
		if strings.Contains(report, "a command can read the password in HTTPS_PROXY") != test.visible || strings.Contains(report, "synthetic-proxy-password") {
			t.Fatalf("%+v: limitations = %v", test, limitations)
		}
	}
}
