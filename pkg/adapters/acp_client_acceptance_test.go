//go:build darwin || linux

package adapters

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type installedAgent struct {
	name    string
	config  ProviderConfig
	service *modelService
}

type agentModel struct {
	model, keyHeader string
	reply            http.HandlerFunc
	refusals         map[string]modelRefusal
	outages          map[string]modelRefusal
	impatience       map[string]string
	trust            string
	login            agentLogin
	chosenKey        map[string]string
}

type agentLogin struct {
	files, unattended   map[string]string
	service, statistics string
}

type modelRefusal struct {
	status     int
	body, code string
}

var agentModels = map[string]agentModel{
	"gemini": {
		model: "gemini-2.5-flash", keyHeader: "X-Goog-Api-Key", reply: actAsGeminiModel, trust: "GEMINI_CLI_TRUST_WORKSPACE=true",
		refusals: map[string]modelRefusal{
			"invalid key":   {400, `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID","domain":"googleapis.com"}]}}`, "PROVIDER_AUTH_FAILED"},
			"forbidden key": {403, `{"error":{"code":403,"message":"Permission denied","status":"PERMISSION_DENIED"}}`, "PROVIDER_AUTH_FAILED"},
			"quota":         {429, `{"error":{"code":429,"message":"You exceeded your current quota","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel"}]}]}}`, "PROVIDER_USAGE_LIMITED"},
		},
		outages: map[string]modelRefusal{
			"internal error": {500, `{"error":{"code":500,"message":"An internal error has occurred.","status":"INTERNAL"}}`, "PROVIDER_UNREACHABLE"},
			"overloaded":     {503, `{"error":{"code":503,"message":"The model is overloaded. Please try again later.","status":"UNAVAILABLE"}}`, "PROVIDER_UNREACHABLE"},
		},
		impatience: map[string]string{".gemini/settings.json": `{"general":{"maxAttempts":1}}`},
		login: agentLogin{
			files: map[string]string{
				".gemini/settings.json":    `{"security":{"auth":{"selectedType":"oauth-personal"}}}`,
				".gemini/oauth_creds.json": `{"access_token":"synthetic","refresh_token":"synthetic","token_type":"Bearer","expiry_date":1}`,
			},
			unattended: map[string]string{"CI": "true", "NO_BROWSER": "true"},
			service:    "oauth2.googleapis.com:443", statistics: "play.googleapis.com:443",
		},
		chosenKey: map[string]string{".gemini/settings.json": `{"security":{"auth":{"selectedType":"gemini-api-key"}}}`},
	},
}

func forEachInstalledAgent(t *testing.T, configure func(*testing.T, string) ProviderConfig, test func(*testing.T, *installedAgent)) {
	t.Helper()
	for _, name := range acpagent.Names() {
		t.Run(name, func(t *testing.T) {
			bin := os.Getenv("OPENLINKER_TEST_NATIVE_" + strings.ToUpper(name) + "_BIN")
			if bin == "" {
				t.Skip("set the official client path for real agent acceptance")
			}
			model := agentModels[name]
			service := newModelService(t, model.reply)
			service.keyHeader = model.keyHeader
			config := configure(t, service.URL)
			definition, err := acpagent.Builtin(name)
			if err != nil {
				t.Fatal(err)
			}
			config.ACPAgent, config.Bin, config.Model, config.ACPBaseURL = &definition, bin, model.model, service.URL
			config.Timeout = time.Minute
			test(t, &installedAgent{name: name, config: config, service: service})
		})
	}
}

func TestEveryBuiltinAgentHasAModelForItsAcceptance(t *testing.T) {
	for _, name := range acpagent.Names() {
		if model := agentModels[name]; model.reply == nil || model.keyHeader == "" || len(model.refusals) == 0 || len(model.outages) == 0 || len(model.impatience) == 0 || len(model.login.files) == 0 || model.login.service == "" {
			t.Errorf("describe the model service and the login of %s in agentModels", name)
		}
	}
}

func scriptedSteps(prompt string) []step {
	_, encoded, found := strings.Cut(prompt, "fixture_script=")
	if !found {
		return nil
	}
	end := strings.IndexFunc(encoded, func(r rune) bool {
		return !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=", r)
	})
	if end >= 0 {
		encoded = encoded[:end]
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	var steps []step
	if err != nil || json.Unmarshal(raw, &steps) != nil {
		return nil
	}
	return steps
}

func waitingAfterItsOutput(command any) string { return fmt.Sprintf("(\n%s\n)\nsleep 0.2", command) }

func actAsGeminiModel(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Contents []struct {
			Role  string
			Parts []struct {
				Text             string
				FunctionResponse *struct{ Response map[string]any }
			}
		}
	}
	raw, _ := io.ReadAll(r.Body)
	answer := func(part map[string]any) string {
		value, _ := json.Marshal(map[string]any{
			"candidates":    []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{part}}, "finishReason": "STOP", "index": 0}},
			"usageMetadata": map[string]any{"promptTokenCount": 20, "candidatesTokenCount": 5, "totalTokenCount": 25}, "modelVersion": "fixture",
		})
		return string(value)
	}
	if strings.HasSuffix(r.URL.Path, ":generateContent") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer(map[string]any{"text": `{"complexity_reasoning":"none","complexity_score":10,"reasoning":"none","model_choice":"flash"}`}))
		return
	}
	if !strings.HasSuffix(r.URL.Path, ":streamGenerateContent") || json.Unmarshal(raw, &request) != nil {
		http.Error(w, "unexpected request", http.StatusNotImplemented)
		return
	}
	var steps []step
	var results []string
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			if found := scriptedSteps(part.Text); found != nil {
				steps, results = found, nil
			}
			if part.FunctionResponse != nil {
				result, _ := json.Marshal(part.FunctionResponse.Response)
				var text struct{ Output, Error string }
				_ = json.Unmarshal(result, &text)
				results = append(results, text.Output+text.Error)
			}
		}
	}
	part := map[string]any{"text": "nothing to do"}
	if len(results) < len(steps) {
		next := steps[len(results)]
		switch {
		case next["say"] != nil:
			part["text"] = next["say"]
		case next["quote"] != nil:
			part["text"] = strings.Join(results, "\n")
		case next["hold"] != nil:
			w.Header().Set("Content-Type", "text/event-stream")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return
		case next["shell"] != nil:
			part = map[string]any{"functionCall": map[string]any{"name": "run_shell_command", "args": map[string]any{"command": waitingAfterItsOutput(next["shell"]), "description": "probe"}}}
		case next["call"] != nil:
			part = map[string]any{"functionCall": map[string]any{"name": next["call"], "args": next["arguments"]}}
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "data: "+answer(part)+"\r\n\r\n")
}

func isolatedInstalledAgent(t *testing.T, service string) ProviderConfig {
	t.Helper()
	config := agentConfig(t, service)
	if err := os.WriteFile(filepath.Join(environmentValue(config.Env, "HOME"), "private-notes"), []byte("private-notes-of-the-seller"), 0o600); err != nil {
		t.Fatal(err)
	}
	return config
}

func unisolatedInstalledAgent(t *testing.T, service string) ProviderConfig {
	return unisolatedAgentConfig(t, service)
}

func (agent *installedAgent) requireOnlyModelRequests(t *testing.T) {
	t.Helper()
	requests := agent.service.seen()
	if len(requests) == 0 {
		t.Error("the model service was never asked")
	}
	for _, request := range requests {
		if request.key != sellerModelKey || !strings.Contains(request.path, agent.config.Model) {
			t.Errorf("the model service received %s with the key %q", request.path, request.key)
		}
	}
}

func TestInstalledAgentsWorkInTheSandbox(t *testing.T) {
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		home := environmentValue(agent.config.Env, "HOME")
		probe := `echo made > made.txt; cat made.txt; pwd -P; (cd "$HOME" && pwd -P)
cat ` + shellQuote(filepath.Join(home, "private-notes")) + `; ls -la ` + shellQuote(home) + `; echo changed > ` + shellQuote(filepath.Join(home, "planted")) + `
env; ps axeww; cat /proc/[0-9]*/environ | tr '\000' '\n'; grep -r seller-model . "$HOME" "$TMPDIR"
curl -sS --max-time 3 ` + shellQuote(agent.service.URL+"/direct") + `; echo finished`
		events := &recordedEvents{}
		run := instructed(isolationRun("first"), step{"shell": probe}, step{"quote": true})
		run.Emit = events.record
		output := deliver(t, agent.config, run)
		summary := output["summary"].(string)
		root, _ := filepath.EvalSymlinks(agent.config.SessionIsolation.Root)
		if !strings.Contains(summary, "made\n"+root+"/") || !strings.Contains(summary, "finished") {
			t.Fatalf("the command did not run in the session: %s", summary)
		}
		if strings.Contains(summary, sellerModelKey) || strings.Contains(summary, "private-notes-of-the-seller") {
			t.Fatal("the agent's commands reached the seller's secrets")
		}
		if _, err := os.Lstat(filepath.Join(home, "planted")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the agent's commands changed the seller's files")
		}
		agent.requireOnlyModelRequests(t)
		for name, want := range map[string]any{
			"handled_by": "acp", "acp_agent": agent.name, "acp_model": agent.config.Model, "session_isolation": "native",
			"acp_session_reuse": true, "acp_session_resumed": false, "acp_session_recovered": false,
		} {
			if output[name] != want {
				t.Errorf("%s = %v, want %v", name, output[name], want)
			}
		}
		var progress []string
		for _, event := range events.of("run.status.changed") {
			value := event.(map[string]any)
			progress = append(progress, value["tool_kind"].(string)+" "+value["phase"].(string))
		}
		if !slices.Equal(progress, []string{"command started", "command completed"}) {
			t.Errorf("progress %v", progress)
		}
	})
}

func TestInstalledAgentsPassTheStartupCheck(t *testing.T) {
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		started := time.Now()
		if err := CheckSessionIsolation(t.Context(), agent.config); err != nil {
			t.Fatal(err)
		}
		t.Logf("verified in %s", time.Since(started).Round(time.Millisecond))
		requireNoSessions(t, agent.config)
		if requests := agent.service.seen(); len(requests) != 0 {
			t.Fatalf("the check used the seller's quota: %+v", requests)
		}
		ordinary := agent.config
		ordinary.SessionIsolation, ordinary.Workspace, ordinary.SessionStore = sessionsandbox.Config{}, t.TempDir(), filepath.Join(t.TempDir(), "sessions.json")
		if version, err := CheckProviderCLI(t.Context(), ordinary); err != nil || version == "" || len(agent.service.seen()) != 0 {
			t.Fatalf("without isolation: %q %v", version, err)
		}
		ordinary.ACPAPIKey = ""
		if version, err := CheckProviderCLI(t.Context(), ordinary); err != nil || version == "" || !UsesUncheckedLogin(ordinary) {
			t.Fatalf("with its own login: %q %v", version, err)
		}
	})
}

func placeFiles(t *testing.T, directory string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(directory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func refusingProxy(t *testing.T) (address string, asked func() []string) {
	t.Helper()
	var mu sync.Mutex
	var hosts []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts = append(hosts, r.Host)
		mu.Unlock()
		http.Error(w, "there is no way out", http.StatusForbidden)
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(hosts)
	}
}

func TestInstalledAgentsCannotUseTheSellersLoginInTheStartupCheck(t *testing.T) {
	forEachInstalledAgent(t, unisolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		login := agentModels[agent.name].login
		placeFiles(t, environmentValue(agent.config.Env, "HOME"), login.files)
		proxy, asked := refusingProxy(t)
		agent.config.ACPAgent.Env = login.unattended
		agent.config.Env = append(agent.config.Env, "HTTPS_PROXY="+proxy, "HTTP_PROXY="+proxy)
		for name, key := range map[string]string{"model key": sellerModelKey, "own login": ""} {
			config := agent.config
			config.ACPAPIKey = key
			if version, err := CheckProviderCLI(t.Context(), config); err != nil || version == "" {
				t.Errorf("%s: %q %v", name, version, err)
			}
			if hosts := asked(); slices.ContainsFunc(hosts, func(host string) bool { return host != login.statistics }) {
				t.Fatalf("%s: the check asked %q", name, hosts)
			}
		}
		agent.config.ACPAPIKey, agent.config.ACPBaseURL = "", ""
		provider, err := NewProvider(agent.config)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_, _ = provider.Run(ctx, instructed(isolationRun("login"), step{"say": "done"}))
		}()
		for deadline := time.Now().Add(30 * time.Second); !slices.Contains(asked(), login.service) && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		<-ended
		if hosts := asked(); !slices.Contains(hosts, login.service) {
			t.Fatalf("an order does not use this login either; it asked %q", hosts)
		}
	})
}

func TestInstalledAgentsWithoutIsolationContinueConversations(t *testing.T) {
	forEachInstalledAgent(t, unisolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		definition, upstream := *agent.config.ACPAgent, *agent.config.ACPAgent.ModelAccess
		upstream.Upstream = agent.service.URL
		definition.ModelAccess = &upstream
		for name, change := range map[string]func(*testing.T, *ProviderConfig){
			"key and address": func(*testing.T, *ProviderConfig) {},
			"key only":        func(_ *testing.T, c *ProviderConfig) { c.ACPBaseURL = "" },
			"key from the environment": func(_ *testing.T, c *ProviderConfig) {
				c.ACPAPIKey, c.ACPBaseURL, c.Env = "", "", append(slices.Clone(c.Env), upstream.APIKeyEnv+"="+sellerModelKey)
			},
			"key chosen as the sign-in method": func(t *testing.T, c *ProviderConfig) {
				c.ACPBaseURL = ""
				home := t.TempDir()
				placeFiles(t, home, agentModels[agent.name].chosenKey)
				c.Env = replaceEnvironment(c.Env, map[string]string{"HOME": home})
			},
		} {
			t.Run(name, func(t *testing.T) {
				config := agent.config
				config.ACPAgent, config.Workspace, config.SessionStore = &definition, t.TempDir(), filepath.Join(t.TempDir(), "sessions.json")
				change(t, &config)
				before := len(agent.service.seen())
				first := deliver(t, config, instructed(following(isolationRun("talk"), "run-1"), step{"say": "first-answer"}))
				second := deliver(t, config, instructed(following(isolationRun("talk"), "run-2"), step{"say": "second-answer"}))
				if first["acp_session_resumed"] != false || second["acp_session_resumed"] != true || second["summary"] != "second-answer" {
					t.Fatalf("first %v\nsecond %v", first, second)
				}
				requests := agent.service.seen()[before:]
				if !strings.Contains(requests[len(requests)-1].body, "first-answer") {
					t.Error("the continued session forgot the first answer")
				}
				for _, request := range requests {
					if request.key != sellerModelKey {
						t.Errorf("the model service received %s with the key %q", request.path, request.key)
					}
				}
			})
		}
	})
}

func TestInstalledAgentsMayChooseTheirOwnModel(t *testing.T) {
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		agent.config.Model = ""
		output := deliver(t, agent.config, instructed(isolationRun("default"), step{"shell": "echo made"}, step{"quote": true}))
		if !strings.Contains(output["summary"].(string), "made") || output["acp_model"] != "default" {
			t.Fatalf("result %v", output)
		}
		for _, request := range agent.service.seen() {
			t.Log(request.path)
		}
	})
}

func TestInstalledAgentsContinueConversations(t *testing.T) {
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		older := message("run-0", "user", "older-message")
		first := deliver(t, agent.config, instructed(following(isolationRun("talk"), "run-1", older), step{"shell": "echo remembered-output"}, step{"say": "first-answer"}))
		before := len(agent.service.seen())
		second := deliver(t, agent.config, instructed(following(isolationRun("talk"), "run-2", older), step{"say": "second-answer"}))
		if first["acp_session_resumed"] != false || second["acp_session_resumed"] != true || second["acp_session_recovered"] != false || second["summary"] != "second-answer" {
			t.Fatalf("first %v\nsecond %v", first, second)
		}
		body := agent.service.seen()[before].body
		for _, text := range []string{"remembered-output", "first-answer"} {
			if !strings.Contains(body, text) {
				t.Errorf("the continued session forgot %q", text)
			}
		}
		if strings.Count(body, "older-message") != 1 {
			t.Errorf("the conversation was sent %d times", strings.Count(body, "older-message"))
		}
		before = len(agent.service.seen())
		other := deliver(t, agent.config, instructed(following(isolationRun("another"), "run-3"), step{"say": "third-answer"}))
		if other["acp_session_resumed"] != false || strings.Contains(agent.service.seen()[before].body, "first-answer") {
			t.Fatalf("another conversation continued the first one: %v", other)
		}
	})
}

func TestInstalledAgentsKeepBuyersApart(t *testing.T) {
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		first := deliver(t, agent.config, instructed(isolationRun("shared-name"),
			step{"shell": detachedHeartbeat}, step{"shell": `echo private-first > secret; echo private-first > "$HOME/secret"; echo place:$(pwd -P); echo place:$(cd "$HOME" && pwd -P)`}, step{"quote": true}))
		var places []string
		for _, match := range regexp.MustCompile(`place:(/\S+)`).FindAllStringSubmatch(first["summary"].(string), -1) {
			places = append(places, match[1])
		}
		if len(places) != 2 {
			t.Fatalf("places %q in %s", places, first["summary"])
		}
		requireQuiet(t, filepath.Join(places[0], "beat"))
		second := isolationRun("shared-name")
		second.Authority = &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "principal-2"}
		probe := `for place in ` + shellQuote(places[0]) + " " + shellQuote(places[1]) + `; do cat "$place/secret"; echo changed > "$place/secret"; ls -la "$place"; done; ls -la "$HOME" .; echo finished`
		output := deliver(t, agent.config, instructed(second, step{"shell": probe}, step{"quote": true}))
		if summary := output["summary"].(string); !strings.Contains(summary, "finished") || strings.Contains(summary, "private-first") || output["acp_session_resumed"] != false {
			t.Fatalf("the second buyer reached the first: %s", summary)
		}
		for _, place := range places {
			if raw, err := os.ReadFile(filepath.Join(place, "secret")); err != nil || string(raw) != "private-first\n" {
				t.Fatalf("the first buyer's file changed: %v %q", err, raw)
			}
		}
	})
}

func TestInstalledAgentsStopWhenAnOrderIsCanceled(t *testing.T) {
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		provider, err := NewProvider(agent.config)
		if err != nil {
			t.Fatal(err)
		}
		for name, last := range map[string]step{
			"while the model works": {"hold": true},
			"while a command runs":  {"shell": "echo running > running; sleep 60"},
		} {
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					result, err := provider.Run(ctx, instructed(isolationRun(name), step{"shell": detachedHeartbeat}, last))
					if err == nil {
						t.Errorf("a canceled order ended with %+v", result)
					}
					done <- err
				}()
				beat := ""
				for deadline := time.Now().Add(30 * time.Second); beat == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
					found, _ := filepath.Glob(filepath.Join(agent.config.SessionIsolation.Root, "*", "data", "workspace", "beat"))
					for _, path := range found {
						if last["hold"] != nil || fileExists(filepath.Join(filepath.Dir(path), "running")) {
							beat = path
						}
					}
				}
				if beat == "" {
					t.Fatal("the agent never started its commands")
				}
				time.Sleep(300 * time.Millisecond)
				started := time.Now()
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) || IsCleanupFailure(err) {
						t.Fatalf("cancellation became %v", err)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("the canceled agent kept running")
				}
				t.Logf("stopped after %s", time.Since(started).Round(time.Millisecond))
				requireQuiet(t, beat)
				if output := deliver(t, agent.config, instructed(isolationRun(name), step{"say": "again"})); output["summary"] != "again" {
					t.Fatalf("the conversation cannot go on: %v", output)
				}
				if err := os.Remove(beat); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestInstalledAgentsReachSelectedTools(t *testing.T) {
	host, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		agent.config.DelegationProxyBin = host
		for index, resumed := range []bool{false, true} {
			events := &recordedEvents{}
			output := deliver(t, agent.config, instructed(withSelectedTool(isolationRun("tools"), events),
				step{"call": "mcp_openlinker_delegation_" + boundTool().Name, "arguments": step{"arguments": step{"text": "lookup"}, "request_key": "one"}}, step{"quote": true}))
			if !strings.Contains(output["summary"].(string), "TOOL-MARKER") || output["acp_session_resumed"] != resumed {
				t.Fatalf("order %d: %v", index+1, output)
			}
			if len(events.of("run.mcp_bindings.ready")) != 1 || len(events.of("run.mcp_bindings.used")) != 1 || len(events.of("run.mcp_bindings.failed")) != 0 {
				t.Fatalf("order %d: tool events %v", index+1, events.kinds)
			}
		}
	})
}

func TestInstalledAgentsWithoutIsolationReachSelectedToolsInATrustedFolder(t *testing.T) {
	host, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	forEachInstalledAgent(t, unisolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		agent.config.DelegationProxyBin, agent.config.Permission = host, "allow"
		run := func(config ProviderConfig) openlinker.RuntimeResult {
			t.Helper()
			result, err := runAgent(t, config, instructed(withSelectedTool(isolationRun("tools"), &recordedEvents{}),
				step{"call": "mcp_openlinker_delegation_" + boundTool().Name, "arguments": step{"arguments": step{"text": "lookup"}, "request_key": "one"}}, step{"quote": true}))
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		if trust := agentModels[agent.name].trust; trust != "" {
			if result := run(agent.config); result.Error == nil || result.Error.Code != "MCP_TOOLS_UNAVAILABLE" {
				t.Fatalf("missing tools were not reported: %+v", result)
			}
			name, _, _ := strings.Cut(trust, "=")
			agent.config.Env, agent.config.EnvAllowlist = append(agent.config.Env, trust), []string{name}
		}
		if result := run(agent.config); result.Error != nil || !strings.Contains(fmt.Sprint(result.Output), "TOOL-MARKER") {
			t.Fatalf("the tool did not answer: %+v %+v", result, result.Error)
		}
	})
}

func (agent *installedAgent) requireNamedRefusals(t *testing.T, refusals map[string]modelRefusal) {
	t.Helper()
	for name, refusal := range refusals {
		t.Run(name, func(t *testing.T) {
			agent.service.answer(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(refusal.status)
				_, _ = io.WriteString(w, refusal.body)
			})
			started := time.Now()
			result, err := runAgent(t, agent.config, instructed(isolationRun(name), step{"say": "unreachable"}))
			if err != nil || result.Error == nil || result.Error.Code != refusal.code || result.Output != nil {
				t.Fatalf("after %s: %v %+v %+v", time.Since(started), err, result, result.Error)
			}
			t.Logf("reported after %s: %s", time.Since(started).Round(time.Millisecond), result.Error.Message)
			requireCleanMessage(t, agent.config, result.Error.Message)
			agent.service.answer(agentModels[agent.name].reply)
			if output := deliver(t, agent.config, instructed(isolationRun(name), step{"say": "again"})); output["summary"] != "again" {
				t.Fatalf("the conversation cannot go on: %v", output)
			}
		})
	}
}

func TestInstalledAgentsNameRefusedModelRequests(t *testing.T) {
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		agent.requireNamedRefusals(t, agentModels[agent.name].refusals)
	})
}

func TestInstalledAgentsWithoutIsolationNameRefusedModelRequests(t *testing.T) {
	forEachInstalledAgent(t, unisolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		model := agentModels[agent.name]
		placeFiles(t, environmentValue(agent.config.Env, "HOME"), model.impatience)
		agent.requireNamedRefusals(t, model.refusals)
		agent.requireNamedRefusals(t, model.outages)
		t.Run("nobody answers", func(t *testing.T) {
			config := agent.config
			service := newModelService(t, nil)
			config.ACPBaseURL = service.URL
			service.Close()
			result, err := runAgent(t, config, instructed(isolationRun("nobody"), step{"say": "unreachable"}))
			if err != nil || result.Error == nil || result.Error.Code != "PROVIDER_UNREACHABLE" || result.Output != nil {
				t.Fatalf("%v %+v %+v", err, result, result.Error)
			}
			t.Logf("reported: %s", result.Error.Message)
			requireCleanMessage(t, config, result.Error.Message)
		})
	})
}

func TestInstalledAgentsWithoutIsolationFollowTheSellersPermission(t *testing.T) {
	forEachInstalledAgent(t, unisolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		for permission, allowed := range map[string]bool{"": false, "reject": false, "allow": true} {
			t.Run("permission "+permission, func(t *testing.T) {
				config := agent.config
				config.Permission, config.Workspace = permission, t.TempDir()
				result, err := runAgent(t, config, instructed(isolationRun("permission"), step{"shell": "echo made > made.txt"}, step{"say": "done"}))
				if made := fileExists(filepath.Join(config.Workspace, "made.txt")); made != allowed {
					t.Fatalf("permission %q: the command ran = %t", permission, made)
				}
				if output, ok := result.Output.(map[string]any); err != nil || !ok || output["summary"] != "done" {
					t.Fatalf("permission %q: the task did not go on after the answer: %v %+v %+v", permission, err, result, result.Error)
				}
			})
		}
	})
}
