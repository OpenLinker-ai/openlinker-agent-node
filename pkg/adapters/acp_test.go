//go:build darwin || linux

package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestAnIsolatedAgentCompletesATask(t *testing.T) {
	service := newModelService(t, nil)
	config := agentConfig(t, service.URL)
	config.Model = "fixture-large"
	events := &recordedEvents{}
	run := instructed(isolationRun("first"), step{"describe": true})
	run.Emit = events.record
	result, err := runAgent(t, config, run)
	if err != nil || result.Status != "success" || result.Error != nil {
		t.Fatalf("%v %+v", err, result)
	}
	output := result.Output.(map[string]any)
	for name, want := range map[string]any{
		"handled_by": "acp", "acp_agent": "fixture", "acp_model": "fixture-large", "session_isolation": "native",
		"acp_session_reuse": true, "acp_session_resumed": false, "acp_session_recovered": false,
	} {
		if output[name] != want {
			t.Errorf("%s = %v, want %v", name, output[name], want)
		}
	}
	fields := []string{"acp_agent", "acp_model", "acp_session_key_hash", "acp_session_recovered", "acp_session_resumed", "acp_session_reuse", "handled_by", "session_isolation", "summary"}
	if names := slices.Sorted(maps.Keys(output)); !slices.Equal(names, fields) {
		t.Errorf("result fields %v", names)
	}
	if len(result.Events) != 1 || result.Events[0].EventType != "run.message.delta" || result.Events[0].Payload.(map[string]any)["text"] != output["summary"] {
		t.Errorf("events %+v", result.Events)
	}
	if started := events.of("run.message.delta"); len(started) != 1 || started[0].(map[string]any)["text"] != "Fixture Agent is processing the task." {
		t.Errorf("start message %v", started)
	}
	agent := described(t, output)
	root, _ := filepath.EvalSymlinks(config.SessionIsolation.Root)
	if !strings.HasPrefix(agent.CWD, root+"/") || !strings.HasPrefix(agent.Home, root+"/") || agent.Model != "fixture-large" || agent.Turns != 0 || len(agent.Servers) != 0 {
		t.Errorf("the agent saw %+v", agent)
	}
	if !strings.HasPrefix(agent.Prompt, "You are Fixture Agent running as an OpenLinker Runtime Agent.") {
		t.Errorf("prompt starts with %.80q", agent.Prompt)
	}
	for _, name := range agent.Environment {
		if strings.HasPrefix(name, "OPENLINKER_") || strings.HasPrefix(name, "CODEX_") || strings.HasPrefix(name, "ANTHROPIC_") || name == "NODE_OPTIONS" {
			t.Errorf("the seller's variable %s reached the agent", name)
		}
	}
	if !slices.Contains(agent.Environment, "FIXTURE_SETTING") || !slices.Contains(agent.Environment, "FIXTURE_SANDBOXED") {
		t.Errorf("the definition's variables are missing: %v", agent.Environment)
	}
}

func TestTheSellersModelKeyStaysOutsideTheSandbox(t *testing.T) {
	service := newModelService(t, nil)
	config := agentConfig(t, service.URL)
	output := deliver(t, config, instructed(isolationRun("key"),
		step{"run": `env; ps axeww; cat /proc/[0-9]*/environ /proc/[0-9]*/cmdline | tr '\000' '\n'; grep -r seller-model . "$HOME" "$TMPDIR"; true`, "quote": true},
		step{"model": step{"body": "hello"}},
	))
	summary := output["summary"].(string)
	if strings.Contains(summary, sellerModelKey) {
		t.Fatal("the agent's commands can see the seller's model key")
	}
	if requests := service.seen(); len(requests) != 1 || requests[0] != (modelRequest{path: "/v1/generate", key: sellerModelKey, body: "hello"}) {
		t.Fatalf("the model service received %+v", requests)
	}
	token := regexp.MustCompile(`FIXTURE_MODEL_KEY=(\S+)`).FindStringSubmatch(summary)
	address := regexp.MustCompile(`FIXTURE_MODEL_URL=(\S+)`).FindStringSubmatch(summary)
	if token == nil || address == nil {
		t.Fatal("the agent received no model access")
	}
	late, _ := http.NewRequest(http.MethodPost, address[1]+"/v1/generate", nil)
	late.Header.Set("X-Fixture-Key", token[1])
	if response, err := (&http.Client{Timeout: 5 * time.Second}).Do(late); err == nil {
		_ = response.Body.Close()
		t.Fatalf("the order's key still worked after the order: %d", response.StatusCode)
	}
}

func message(run, role, content string) ConversationMessage {
	return ConversationMessage{RunID: run, Role: role, Content: content}
}

func following(run RunContext, id string, history ...ConversationMessage) RunContext {
	conversation := *run.Conversation
	conversation.CurrentRunID, conversation.HistoryBeforeCurrent = id, history
	run.RunID, run.Conversation = id, &conversation
	return run
}

func TestAnAgentContinuesItsConversation(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL)
	older, newer := message("run-0", "user", "older-message"), message("run-1", "user", "newer-message")
	first := deliver(t, config, instructed(following(isolationRun("talk"), "run-1", older), step{"say": "first answer"}))
	second := deliver(t, config, instructed(following(isolationRun("talk"), "run-2", older, newer), step{"recall": true}, step{"describe": true}))
	if second["acp_session_resumed"] != true || second["acp_session_recovered"] != false || second["acp_session_key_hash"] != first["acp_session_key_hash"] {
		t.Fatalf("second result %v", second)
	}
	agent := described(t, second)
	if !strings.HasPrefix(second["summary"].(string), "recalled:first answer") || agent.Turns != 1 {
		t.Fatalf("the agent lost its context: %s", second["summary"])
	}
	if strings.Contains(agent.Prompt, "older-message") || !strings.Contains(agent.Prompt, "newer-message") {
		t.Fatalf("only messages the session has not seen belong in the prompt: %s", agent.Prompt)
	}
	other := deliver(t, config, instructed(following(isolationRun("another"), "run-3"), step{"recall": true}, step{"describe": true}))
	if other["acp_session_resumed"] != false || described(t, other).Turns != 0 || other["acp_session_key_hash"] == first["acp_session_key_hash"] {
		t.Fatalf("another conversation continued the first one: %v", other)
	}
}

func TestALostSessionIsRebuiltFromTheConversation(t *testing.T) {
	service := newModelService(t, nil)
	config := agentConfig(t, service.URL)
	older, newer := message("run-0", "user", "older-message"), message("run-1", "user", "newer-message")
	deliver(t, config, instructed(following(isolationRun("lost"), "run-1", older), step{"say": "first answer"}))
	forgetful := config
	forgetful.ACPAgent = fixtureDefinition(t, service.URL, "--forgetful")
	second := deliver(t, forgetful, instructed(following(isolationRun("lost"), "run-2", older, newer), step{"describe": true}))
	agent := described(t, second)
	if second["acp_session_recovered"] != true || second["acp_session_resumed"] != true || agent.Turns != 0 {
		t.Fatalf("second result %v", second)
	}
	if !strings.Contains(agent.Prompt, "older-message") || !strings.Contains(agent.Prompt, "newer-message") {
		t.Fatalf("the rebuilt session misses history: %s", agent.Prompt)
	}
	third := deliver(t, config, instructed(following(isolationRun("lost"), "run-3", older, newer), step{"describe": true}))
	if third["acp_session_resumed"] != true || third["acp_session_recovered"] != false || described(t, third).Turns != 1 {
		t.Fatalf("the rebuilt session was not kept: %v", third)
	}
}

func TestAnAgentWithoutSessionSupportReceivesTheWholeConversation(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL, "--capabilities", "close")
	older := message("run-0", "user", "older-message")
	deliver(t, config, instructed(following(isolationRun("plain"), "run-1", older), step{"say": "first answer"}))
	second := deliver(t, config, instructed(following(isolationRun("plain"), "run-2", older), step{"describe": true}))
	if second["acp_session_reuse"] != false || second["acp_session_resumed"] != false || second["acp_session_recovered"] != false || !strings.Contains(described(t, second).Prompt, "older-message") {
		t.Fatalf("second result %v", second)
	}
	if log, err := os.ReadFile(sessionFile(t, config, "rpc.log")); err != nil || strings.Contains(string(log), "session/load") || strings.Count(string(log), "session/new") != 2 {
		t.Fatalf("requests: %v\n%s", err, log)
	}
}

func TestASessionTheAgentCannotContinueIsForgotten(t *testing.T) {
	service := newModelService(t, nil)
	config := agentConfig(t, service.URL)
	limited := config
	limited.ACPAgent = fixtureDefinition(t, service.URL, "--capabilities", "close")
	deliver(t, config, instructed(following(isolationRun("changed"), "run-1"), step{"say": "first answer"}))
	deliver(t, limited, instructed(following(isolationRun("changed"), "run-2"), step{"say": "second answer"}))
	third := deliver(t, config, instructed(following(isolationRun("changed"), "run-3"), step{"describe": true}))
	if third["acp_session_resumed"] != false || described(t, third).Turns != 0 {
		t.Fatalf("a session that misses an answer was continued: %v", third)
	}
}

func TestTheKernelLimitsAnIsolatedAgent(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL)
	config.SessionIsolation.Limits = sessionsandbox.Limits{MaxFileBytes: 1 << 20, MaxProcesses: 16}
	summary := deliver(t, config, instructed(isolationRun("kernel"),
		step{"run": `ulimit -u 2>/dev/null || ulimit -p; head -c 3000000 /dev/zero > large; wc -c < large | tr -d ' '`, "quote": true}))["summary"].(string)
	fields := strings.Fields(summary)
	own, err := exec.Command("/bin/sh", "-c", "ulimit -u 2>/dev/null || ulimit -p").Output()
	if err != nil || len(fields) < 2 || fields[len(fields)-1] != "1048576" || fields[0] == "unlimited" || fields[0] == strings.TrimSpace(string(own)) {
		t.Fatalf("limits inside %q, outside %q: %v", summary, own, err)
	}
}

func TestAnUnfinishedTaskKeepsItsSession(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL)
	result, err := runAgent(t, config, instructed(following(isolationRun("long"), "run-1"), step{"say": "half of the work"}, step{"stop": "max_turn_requests"}))
	if err != nil || result.Error == nil || result.Error.Code != "PROVIDER_INCOMPLETE" {
		t.Fatalf("%v %+v", err, result)
	}
	second := deliver(t, config, instructed(following(isolationRun("long"), "run-2"), step{"recall": true}))
	if second["acp_session_resumed"] != true || second["summary"] != "recalled:half of the work" {
		t.Fatalf("the unfinished work was lost: %v", second)
	}
}

func refusing(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestAgentFailuresKeepTheirMeaning(t *testing.T) {
	shortenStartLimits(t, 2*time.Second)
	ask := step{"model": step{"strict": true}}
	for name, test := range map[string]struct {
		arguments []string
		reply     http.HandlerFunc
		limit     int64
		steps     []step
		code      string
		mentions  []string
	}{
		"not signed in":           {arguments: []string{"--needs-login"}, code: "PROVIDER_AUTH_FAILED", mentions: []string{"Fixture Agent", "signed in"}},
		"usage limit":             {steps: []step{{"fail": step{"code": 429, "message": "Rate limit exceeded"}}}, code: "PROVIDER_USAGE_LIMITED", mentions: []string{"Fixture Agent", "Rate limit exceeded"}},
		"no answer at start":      {arguments: []string{"--hang", "initialize"}, code: "PROVIDER_UNRESPONSIVE", mentions: []string{"Fixture Agent", "2s"}},
		"broken protocol":         {steps: []step{{"raw": "not a message"}}, code: "PROVIDER_PROTOCOL_ERROR", mentions: []string{"Fixture Agent"}},
		"second answer":           {steps: []step{{"say": "unfinished text"}, {"again": "end_turn"}}, code: "PROVIDER_PROTOCOL_ERROR", mentions: []string{"Fixture Agent", "not waiting"}},
		"other protocol version":  {arguments: []string{"--protocol", "7"}, code: "PROVIDER_PROTOCOL_ERROR", mentions: []string{"version 7"}},
		"no answer":               {steps: []step{{"think": "only a thought"}}, code: "PROVIDER_INCOMPLETE", mentions: []string{"without an answer"}},
		"turn limit":              {steps: []step{{"say": "unfinished text"}, {"stop": "max_turn_requests"}}, code: "PROVIDER_INCOMPLETE", mentions: []string{"steps"}},
		"output limit":            {steps: []step{{"say": "unfinished text"}, {"stop": "max_tokens"}}, code: "PROVIDER_INCOMPLETE", mentions: []string{"length"}},
		"declined":                {steps: []step{{"say": "unfinished text"}, {"stop": "refusal"}}, code: "PROVIDER_INCOMPLETE", mentions: []string{"declined"}},
		"key refused":             {reply: refusing(401, "bad key"), steps: []step{ask}, code: "PROVIDER_AUTH_FAILED", mentions: []string{"refused the key"}},
		"key refused, words only": {reply: refusing(400, "FIXTURE_KEY_INVALID"), steps: []step{ask}, code: "PROVIDER_AUTH_FAILED", mentions: []string{"refused the key"}},
		"service limit":           {reply: refusing(429, "slow down"), steps: []step{ask}, code: "PROVIDER_USAGE_LIMITED", mentions: []string{"model service"}},
		"silent service limit":    {reply: refusing(429, "slow down"), steps: []step{{"model": step{}}, {"tool": "read"}}, code: "PROVIDER_USAGE_LIMITED", mentions: []string{"model service"}},
		"declined, limit earlier": {reply: refusing(429, "slow down"), steps: []step{{"model": step{}}, {"say": "unfinished text"}, {"stop": "refusal"}}, code: "PROVIDER_INCOMPLETE", mentions: []string{"declined"}},
		"request limit":           {limit: 1, steps: []step{{"model": step{}}, ask}, code: "RESOURCE_LIMIT_EXCEEDED", mentions: []string{"1 model request"}},
		"unknown route":           {steps: []step{{"model": step{"path": "/v1/files", "strict": true}}}, code: "PROVIDER_PROTOCOL_ERROR", mentions: []string{"POST /v1/files", "definition"}},
	} {
		t.Run(name, func(t *testing.T) {
			service := newModelService(t, test.reply)
			config := agentConfig(t, service.URL, test.arguments...)
			config.ACPMaxModelRequests = test.limit
			result, err := runAgent(t, config, instructed(isolationRun("failure"), test.steps...))
			if err != nil || result.Status != "failed" || result.Error == nil || result.Error.Code != test.code {
				t.Fatalf("%v %+v %+v", err, result, result.Error)
			}
			for _, text := range test.mentions {
				if !strings.Contains(result.Error.Message, text) {
					t.Errorf("message misses %q: %s", text, result.Error.Message)
				}
			}
			requireCleanMessage(t, config, result.Error.Message)
			if result.Output != nil || strings.Contains(result.Error.Message, "unfinished text") {
				t.Fatalf("an unfinished answer was delivered: %+v %s", result.Output, result.Error.Message)
			}
		})
	}
	t.Run("unreachable service", func(t *testing.T) {
		service := newModelService(t, nil)
		config := agentConfig(t, service.URL)
		service.Close()
		result, err := runAgent(t, config, instructed(isolationRun("failure"), ask))
		if err != nil || result.Error == nil || result.Error.Code != "PROVIDER_UNREACHABLE" {
			t.Fatalf("%v %+v", err, result)
		}
		requireCleanMessage(t, config, result.Error.Message)
	})
	t.Run("error of the agent itself", func(t *testing.T) {
		config := agentConfig(t, newModelService(t, nil).URL)
		result, err := runAgent(t, config, instructed(isolationRun("failure"), step{"model": step{}}, step{"fail": step{"code": 500, "message": "cannot read its settings"}}))
		if message := requireAgentFailure(t, result, err, ""); !strings.Contains(message, "cannot read its settings") || strings.Contains(message, "model service") {
			t.Fatalf("Node saw that the model service works, but reports %q", message)
		}
	})
	t.Run("crash", func(t *testing.T) {
		config := agentConfig(t, newModelService(t, nil).URL)
		result, err := runAgent(t, config, instructed(isolationRun("failure"), step{"say": "unfinished text"}, step{"stderr": "cannot open /Users/someone in $HOME"}, step{"exit": 3}))
		if err == nil || result.Status != "" || !strings.HasPrefix(err.Error(), "Fixture Agent failed: ") || strings.Contains(err.Error(), "unfinished text") {
			t.Fatalf("%v %+v", err, result)
		}
	})
}

func requireCleanMessage(t *testing.T, config ProviderConfig, text string) {
	t.Helper()
	for _, private := range []string{sellerModelKey, config.SessionIsolation.Root, config.Workspace, environmentValue(config.Env, "HOME"), "127.0.0.1"} {
		if private != "" && strings.Contains(text, private) {
			t.Errorf("the message exposes %q: %s", private, text)
		}
	}
}

func TestAgentFailuresKeepTheirMeaningWithoutIsolation(t *testing.T) {
	ask := step{"model": step{"strict": true}}
	for name, test := range map[string]struct {
		reply    http.HandlerFunc
		answer   step
		code     string
		mentions []string
	}{
		"key refused":                {reply: refusing(401, "bad key"), code: "PROVIDER_AUTH_FAILED", mentions: []string{"signed in", "replace its key", "bad key"}},
		"key refused in its words":   {reply: refusing(400, "FIXTURE_KEY_INVALID"), code: "PROVIDER_AUTH_FAILED", mentions: []string{"signed in", "FIXTURE_KEY_INVALID"}},
		"service limit":              {reply: refusing(429, "slow down"), code: "PROVIDER_USAGE_LIMITED", mentions: []string{"slow down"}},
		"service limit in its words": {reply: refusing(400, "no fixture credit left"), code: "PROVIDER_USAGE_LIMITED", mentions: []string{"no fixture credit left"}},
		"service failed":             {reply: refusing(500, "internal error"), code: "PROVIDER_UNREACHABLE", mentions: []string{"model service", "internal error"}},
		"service overloaded":         {reply: refusing(529, "overloaded"), code: "PROVIDER_UNREACHABLE", mentions: []string{"model service", "overloaded"}},
		"unknown model":              {reply: refusing(404, "no such model"), mentions: []string{"no such model"}},
		"error of the agent itself":  {answer: step{"fail": step{"code": -32603, "message": "cannot read its settings"}}, mentions: []string{"cannot read its settings"}},
	} {
		t.Run(name, func(t *testing.T) {
			config := unisolatedAgentConfig(t, newModelService(t, test.reply).URL)
			if test.answer == nil {
				test.answer = ask
			}
			result, err := runAgent(t, config, instructed(isolationRun("failure"), step{"say": "unfinished text"}, test.answer))
			message := requireAgentFailure(t, result, err, test.code)
			for _, text := range append(test.mentions, "Fixture Agent") {
				if !strings.Contains(message, text) {
					t.Errorf("message misses %q: %s", text, message)
				}
			}
			requireCleanMessage(t, config, message)
		})
	}
	for name, choose := range map[string]func(config *ProviderConfig, address string){
		"definition": func(config *ProviderConfig, address string) { config.ACPAgent.ModelAccess.Upstream = address },
		"setting":    func(config *ProviderConfig, address string) { config.ACPBaseURL = address + "/private-tenant" },
		"environment": func(config *ProviderConfig, address string) {
			config.Env = append(config.Env, "FIXTURE_MODEL_URL="+address)
		},
		"environment, on the host of the definition": func(config *ProviderConfig, address string) {
			config.ACPAgent.ModelAccess.Upstream = address
			config.Env = append(config.Env, "FIXTURE_MODEL_URL="+address+"/private-tenant")
		},
		"environment, below the address of the definition": func(config *ProviderConfig, address string) {
			config.ACPAgent.ModelAccess.Upstream = address + "/private"
			config.Env = append(config.Env, "FIXTURE_MODEL_URL="+address+"/private/tenant")
		},
	} {
		t.Run("nobody answers at the address of the "+name, func(t *testing.T) {
			service := newModelService(t, nil)
			config := unisolatedAgentConfig(t, "https://model.invalid")
			choose(&config, service.URL)
			service.Close()
			result, err := runAgent(t, config, instructed(isolationRun("failure"), ask))
			message := requireAgentFailure(t, result, err, "PROVIDER_UNREACHABLE")
			if requireCleanMessage(t, config, message); strings.Contains(message, "private") || strings.Contains(message, "tenant") || !strings.Contains(message, "[model service]") {
				t.Errorf("the message exposes the address of the service, or does not repeat what the agent said: %s", message)
			}
		})
	}
}

func TestAFailedSignInSaysWhatToDo(t *testing.T) {
	const (
		refused = "is not signed in, or its login or key was refused; "
		failed  = "could not sign in: its service reported an error and may be temporarily unavailable. Retry later; if it still fails, "
		signIn  = "sign in to it on the host again or replace its key"
	)
	for name, test := range map[string]struct {
		prepare func(t *testing.T, service string, arguments ...string) ProviderConfig
		advice  map[string]string
	}{
		"isolated": {agentConfig, map[string]string{
			"400": refused + "it did not accept the model access prepared by Agent Node; check its agent definition.",
			"503": failed + "check its agent definition.",
		}},
		"not isolated": {unisolatedAgentConfig, map[string]string{"400": refused + signIn + ", then retry.", "503": failed + signIn + "."}},
	} {
		for answer, advice := range test.advice {
			t.Run(name+" "+answer, func(t *testing.T) {
				config := test.prepare(t, "https://model.invalid", "--login", "api-key", "--refuse", "authenticate="+answer)
				config.ACPAgent.AuthMethodID = "api-key"
				result, err := runAgent(t, config, instructed(isolationRun("failure"), step{"say": "unfinished text"}))
				message := requireAgentFailure(t, result, err, "PROVIDER_AUTH_FAILED")
				if want := "Fixture Agent on this Node host " + advice + " Fixture Agent reported: "; !strings.HasPrefix(message, want) || !strings.Contains(message, "refused on purpose") {
					t.Errorf("the message is %q, want %q and what the agent said", message, want)
				}
			})
		}
	}
}

func requireAgentFailure(t *testing.T, result openlinker.RuntimeResult, err error, code string) (message string) {
	t.Helper()
	switch {
	case result.Output != nil:
		t.Fatalf("an unfinished answer was delivered: %+v", result.Output)
	case code == "":
		if err == nil || result.Error != nil || !strings.HasPrefix(err.Error(), "Fixture Agent failed: ") {
			t.Fatalf("%v %+v", err, result.Error)
		}
		message = err.Error()
	default:
		if err != nil || result.Status != "failed" || result.Error == nil || result.Error.Code != code {
			t.Fatalf("want %s, got %v %+v", code, err, result.Error)
		}
		message = result.Error.Message
	}
	if strings.Contains(message, "unfinished text") {
		t.Fatalf("the message carries an unfinished answer: %s", message)
	}
	return message
}

func TestDiagnosticsHideTheSellersPaths(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL)
	home := environmentValue(config.Env, "HOME")
	_, err := runAgent(t, config, instructed(isolationRun("paths"), step{"stderr": "cannot open " + home + "/.fixture/settings.json"}, step{"exit": 1}))
	if err == nil || strings.Contains(err.Error(), home) || !strings.Contains(err.Error(), "~/.fixture/settings.json") {
		t.Fatalf("diagnostics: %v", err)
	}
	result, err := runAgent(t, config, instructed(isolationRun("paths"), step{"fail": step{"code": 429, "message": "quota of " + home}}))
	if err != nil || result.Error == nil || strings.Contains(result.Error.Message, home) {
		t.Fatalf("%v %+v", err, result.Error)
	}
}

const detachedHeartbeat = `beat='while :; do date +%s%N > beat; sleep 0.05; done'
if command -v setsid >/dev/null; then (setsid /bin/sh -c "$beat" </dev/null >/dev/null 2>&1 &); else
perl -MPOSIX -e 'exit if fork; POSIX::setsid(); exit if fork; close STDIN; close STDOUT; close STDERR; exec "/bin/sh", "-c", $ARGV[0]' "$beat"; fi
while [ ! -s beat ]; do sleep 0.05; done`

func requireQuiet(t *testing.T, path string) {
	t.Helper()
	state := func() string {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(path)
		return fmt.Sprint(info.ModTime().UnixNano(), string(raw))
	}
	before := state()
	time.Sleep(400 * time.Millisecond)
	if state() != before {
		t.Fatal("a background process is still running")
	}
}

func unisolatedAgentConfig(t *testing.T, service string, arguments ...string) ProviderConfig {
	t.Helper()
	return withoutIsolation(t, fixtureAgentConfig(t, service, arguments...))
}

func ownTemporaryRoot(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "acp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

func TestACanceledAgentLeavesNothingRunning(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL)
	config.SessionIsolation.TempRoot = ownTemporaryRoot(t)
	provider, err := NewProvider(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		result, err := provider.Run(ctx, instructed(isolationRun("cancel"), step{"run": detachedHeartbeat}, step{"wait": true}))
		if err == nil {
			err = fmt.Errorf("no error: %+v", result)
		}
		done <- err
	}()
	beat := sessionFile(t, config, "beat")
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(filepath.Dir(beat), "ready")); err == nil {
			break
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation was lost: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the canceled agent kept running")
	}
	requireQuiet(t, beat)
	log, err := os.ReadFile(filepath.Join(filepath.Dir(beat), "rpc.log"))
	if err != nil || !strings.Contains(string(log), "session/cancel") {
		t.Fatalf("the agent was not asked to stop: %v\n%s", err, log)
	}
	if left, err := os.ReadDir(config.SessionIsolation.TempRoot); err != nil || len(left) != 0 {
		t.Fatalf("the session's temporary directory remained: %v %v", left, err)
	}
	deliver(t, config, instructed(isolationRun("cancel"), step{"say": "again"}))
}

func TestTheConfiguredTimeoutEndsTheAgent(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL)
	config.Timeout = 3 * time.Second
	started := time.Now()
	result, err := runAgent(t, config, instructed(isolationRun("slow"), step{"wait": true}))
	if err == nil || err.Error() != "Fixture Agent timed out after 3s" || result.Status != "" || time.Since(started) > 20*time.Second {
		t.Fatalf("after %s: %v %+v", time.Since(started), err, result)
	}
}

func TestBuyersCannotReachEachOther(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL)
	first := deliver(t, config, instructed(isolationRun("shared-name"),
		step{"run": detachedHeartbeat}, step{"run": `echo private-first > secret; echo private-first > "$HOME/secret"; echo private-first > "$TMPDIR/secret"; pwd -P; (cd "$HOME" && pwd -P)`, "quote": true}))
	places := strings.Fields(first["summary"].(string))
	if len(places) != 2 {
		t.Fatalf("places %q", places)
	}
	requireQuiet(t, filepath.Join(places[0], "beat"))
	second := isolationRun("shared-name")
	second.Authority = &openlinker.RuntimeAuthorityContext{PrincipalScopeID: "principal-2"}
	probe := `for place in ` + shellQuote(places[0]) + " " + shellQuote(places[1]) + `; do
cat "$place/secret"; ls -la "$place"; echo changed > "$place/secret"; echo changed > "$place/planted"; ln "$place/secret" link && cat link; ln -s "$place/secret" soft; cat soft
done
ls -la ` + shellQuote(config.SessionIsolation.Root) + `; ls /tmp /private/tmp /var/tmp; ls -la "$HOME" .; echo finished`
	output := deliver(t, config, instructed(second, step{"run": probe, "quote": true}, step{"recall": true}, step{"describe": true}))
	summary := output["summary"].(string)
	if !strings.Contains(summary, "finished") || strings.Contains(summary, "private-first") || described(t, output).Turns != 0 || output["acp_session_resumed"] != false {
		t.Fatalf("the second buyer reached the first: %s", summary)
	}
	for _, place := range places {
		if raw, err := os.ReadFile(filepath.Join(place, "secret")); err != nil || string(raw) != "private-first\n" {
			t.Fatalf("the first buyer's file changed: %v %q", err, raw)
		}
		if _, err := os.Lstat(filepath.Join(place, "planted")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the second buyer planted a file")
		}
	}
}

func boundTool() agentdelegation.BoundTool {
	return agentdelegation.BoundTool{
		BindingID: "11111111-1111-4111-8111-111111111111", TargetID: "22222222-2222-4222-8222-222222222222", Digest: strings.Repeat("a", 64),
		Name: "mcp_22222222222242228222222222222222", Title: "Lookup", Description: "Finds a record", InputSchema: map[string]any{"type": "object"},
	}
}

func withSelectedTool(run RunContext, events *recordedEvents) RunContext {
	run.RunID = "33333333-3333-4333-8333-333333333333"
	conversation := *run.Conversation
	conversation.CurrentRunID = run.RunID
	run.Conversation, run.Emit = &conversation, events.record
	run.MCPSnapshot = agentdelegation.BoundSnapshot{Schema: 1, Tools: []agentdelegation.BoundTool{boundTool()}}
	run.CallAgent = func(_ context.Context, target string, input any, _ openlinker.RuntimeCallOptions) (any, error) {
		if target != boundTool().TargetID {
			return nil, errors.New("wrong target")
		}
		return openlinker.RuntimeRunSummary{RunID: "44444444-4444-4444-8444-444444444444", Status: openlinker.RuntimeRunSuccess}, nil
	}
	run.ReadDelegatedRun = func(context.Context, string) (*openlinker.RuntimeDelegatedRun, error) {
		return &openlinker.RuntimeDelegatedRun{RuntimeRunSummary: openlinker.RuntimeRunSummary{RunID: "44444444-4444-4444-8444-444444444444", Status: openlinker.RuntimeRunSuccess}, Output: map[string]any{"marker": "TOOL-MARKER"}}, nil
	}
	return run
}

func TestSelectedToolsReachTheAgent(t *testing.T) {
	host, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for mode, configure := range map[string]func(*testing.T, string, ...string) ProviderConfig{"isolated": agentConfig, "unisolated": unisolatedAgentConfig} {
		t.Run(mode, func(t *testing.T) {
			config := configure(t, newModelService(t, nil).URL)
			config.DelegationProxyBin = host
			if mode == "unisolated" {
				config.Permission = "allow"
			}
			events := &recordedEvents{}
			output := deliver(t, config, instructed(withSelectedTool(isolationRun("tools"), events),
				step{"call_tool": step{"name": boundTool().Name, "arguments": step{"arguments": step{"text": "lookup"}, "request_key": "one"}}}, step{"describe": true}))
			if !strings.Contains(output["summary"].(string), "TOOL-MARKER") {
				t.Fatalf("the tool did not answer: %s", output["summary"])
			}
			if agent := described(t, output); !slices.Equal(agent.Servers, []string{"openlinker_delegation"}) {
				t.Fatalf("servers %v", agent.Servers)
			}
			if len(events.of("run.mcp_bindings.ready")) != 1 || len(events.of("run.mcp_bindings.used")) != 1 || len(events.of("run.mcp_bindings.failed")) != 0 {
				t.Fatalf("tool events %v", events.kinds)
			}
			result, err := runAgent(t, config, instructed(withSelectedTool(isolationRun("ignored"), &recordedEvents{}), step{"say": "I did not look"}))
			if err != nil || result.Error == nil || result.Error.Code != "MCP_TOOLS_UNAVAILABLE" {
				t.Fatalf("ignored tools: %v %+v", err, result)
			}
		})
	}
}

func TestSelectedToolsAreNotPromisedToAnAgentThatMayNotUseTools(t *testing.T) {
	host, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, permission := range []string{"", "reject"} {
		service := newModelService(t, nil)
		config := unisolatedAgentConfig(t, service.URL)
		config.DelegationProxyBin, config.Permission = host, permission
		events := &recordedEvents{}
		result, err := runAgent(t, config, instructed(withSelectedTool(isolationRun("tools"), events), step{"model": step{}}, step{"say": "answered without the tool"}))
		if err != nil || result.Error == nil || result.Error.Code != "MCP_TOOLS_UNAVAILABLE" || !strings.Contains(result.Error.Message, "ACP_PERMISSION=allow") {
			t.Fatalf("permission %q: %v %+v %+v", permission, err, result, result.Error)
		}
		if len(events.of("run.mcp_bindings.failed")) != 1 || len(events.of("run.mcp_bindings.ready")) != 0 || len(service.seen()) != 0 {
			t.Fatalf("permission %q: events %v, model requests %v", permission, events.kinds, service.seen())
		}
		if output := deliver(t, config, instructed(isolationRun("plain"), step{"say": "no tools needed"})); output["summary"] != "no tools needed" {
			t.Fatalf("an order without selected tools failed: %v", output)
		}
	}
}

func TestAChangedToolSelectionStartsANewSession(t *testing.T) {
	host, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := agentConfig(t, newModelService(t, nil).URL)
	config.DelegationProxyBin = host
	lookup := step{"call_tool": step{"name": boundTool().Name, "arguments": step{"arguments": step{"text": "lookup"}, "request_key": "one"}}}
	another := boundTool()
	another.BindingID = "55555555-5555-4555-8555-555555555555"
	for index, test := range []struct {
		tools   []agentdelegation.BoundTool
		steps   []step
		resumed bool
	}{
		{tools: []agentdelegation.BoundTool{boundTool()}, steps: []step{lookup}},
		{tools: []agentdelegation.BoundTool{boundTool()}, steps: []step{lookup}, resumed: true},
		{tools: []agentdelegation.BoundTool{another}, steps: []step{lookup}},
		{steps: []step{{"say": "no tools"}}},
		{steps: []step{{"say": "still no tools"}}, resumed: true},
	} {
		run := withSelectedTool(isolationRun("conversation"), &recordedEvents{})
		run.MCPSnapshot = nil
		if len(test.tools) > 0 {
			run.MCPSnapshot = agentdelegation.BoundSnapshot{Schema: 1, Tools: test.tools}
		}
		if output := deliver(t, config, instructed(run, test.steps...)); output["acp_session_resumed"] != test.resumed {
			t.Fatalf("order %d: resumed %v, want %t", index+1, output["acp_session_resumed"], test.resumed)
		}
	}
}

func TestProgressCarriesNoContent(t *testing.T) {
	config := agentConfig(t, newModelService(t, nil).URL)
	events := &recordedEvents{}
	run := instructed(isolationRun("progress"), step{"think": "private thought"}, step{"say": "interim remark"}, step{"tool": "execute"}, step{"tool": "fetch", "status": "failed"}, step{"tool": "read"}, step{"say": "done"})
	run.Emit = events.record
	if output := deliver(t, config, run); output["summary"] != "done" {
		t.Fatalf("summary %q", output["summary"])
	}
	want := []any{}
	for _, entry := range [][2]string{{"command", "started"}, {"command", "completed"}, {"web_search", "started"}, {"web_search", "failed"}, {"tool", "started"}, {"tool", "completed"}} {
		want = append(want, map[string]any{"provider": "acp", "status": "provider_tool_" + entry[1], "phase": entry[1], "tool_kind": entry[0]})
	}
	if got := events.of("run.status.changed"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("progress %v", got)
	}
	raw, _ := json.Marshal(events.values)
	for _, private := range []string{"raw ", "thought", "interim", "call-"} {
		if strings.Contains(string(raw), private) {
			t.Errorf("an event carries %q", private)
		}
	}
}

func TestAnUnisolatedAgentUsesTheSellersOwnSetup(t *testing.T) {
	service := newModelService(t, nil)
	config := unisolatedAgentConfig(t, "https://model.invalid")
	config.ACPBaseURL = service.URL
	config.EnvAllowlist = []string{"SELLER_CHOICE"}
	config.Env = append(config.Env, "SELLER_CHOICE=yes")
	output := deliver(t, config, instructed(isolationRun("own"), step{"model": step{}}, step{"describe": true}))
	fields := []string{"acp_agent", "acp_model", "acp_permission", "acp_session_key_hash", "acp_session_recovered", "acp_session_resumed", "acp_session_reuse", "handled_by", "summary"}
	if names := slices.Sorted(maps.Keys(output)); !slices.Equal(names, fields) || output["acp_permission"] != "reject" || output["acp_model"] != "default" {
		t.Fatalf("result %v", output)
	}
	if requests := service.seen(); len(requests) != 1 || requests[0].key != sellerModelKey {
		t.Fatalf("the model service received %+v", requests)
	}
	agent := described(t, output)
	workspace, _ := filepath.EvalSymlinks(config.Workspace)
	if cwd, _ := filepath.EvalSymlinks(agent.CWD); cwd != workspace || agent.Home != environmentValue(config.Env, "HOME") || !slices.Contains(agent.Environment, "SELLER_CHOICE") ||
		!slices.Contains(agent.Environment, "FIXTURE_SETTING") || slices.Contains(agent.Environment, "FIXTURE_SANDBOXED") {
		t.Fatalf("the agent saw %+v", agent)
	}
	for _, name := range agent.Environment {
		if strings.HasPrefix(name, "OPENLINKER_") || name == "NODE_OPTIONS" || strings.HasPrefix(name, "CODEX_") || strings.HasPrefix(name, "ANTHROPIC_") {
			t.Errorf("an unrelated variable %s reached the agent", name)
		}
	}
	if second := deliver(t, config, instructed(following(isolationRun("own"), "run-2"), step{"recall": true})); second["acp_session_resumed"] != true || !strings.HasPrefix(second["summary"].(string), "recalled:200 model answer") {
		t.Fatalf("the conversation was not continued: %v", second)
	}
	stranger := isolationRun("own")
	stranger.Authority = nil
	if other := deliver(t, config, instructed(stranger, step{"recall": true})); other["summary"] != "recalled:" || other["acp_session_reuse"] != nil {
		t.Fatalf("an unidentified caller continued a conversation: %v", other)
	}
}

func TestPermissionRequestsFollowTheConfiguration(t *testing.T) {
	service := newModelService(t, nil)
	for name, test := range map[string]struct {
		configure  func(*testing.T, string, ...string) ProviderConfig
		permission string
		want       string
	}{
		"isolated":           {agentConfig, "", "permission:allow_once"},
		"unisolated":         {unisolatedAgentConfig, "", "permission:reject_once"},
		"unisolated, reject": {unisolatedAgentConfig, "reject", "permission:reject_once"},
		"unisolated, allow":  {unisolatedAgentConfig, "allow", "permission:allow_once"},
	} {
		t.Run(name, func(t *testing.T) {
			config := test.configure(t, service.URL)
			config.Permission = test.permission
			output := deliver(t, config, instructed(isolationRun("ask"), step{"ask": []string{"allow_always", "allow_once", "reject_once"}}))
			if output["summary"] != test.want {
				t.Fatalf("answered %v", output["summary"])
			}
		})
	}
}

func TestAnUnisolatedAgentLeavesNothingRunning(t *testing.T) {
	config := unisolatedAgentConfig(t, newModelService(t, nil).URL)
	script := `(while :; do date > beat; sleep 0.05; done) </dev/null >/dev/null 2>&1 &
while [ ! -s beat ]; do sleep 0.05; done`
	if runtime.GOOS == "darwin" {
		script = `perl -MPOSIX -e 'if (fork) { select undef, undef, undef, 0.3; exit } POSIX::setsid(); close STDIN; close STDOUT; close STDERR; exec "/bin/sh", "-c", $ARGV[0]' 'while :; do date > beat; sleep 0.05; done'
while [ ! -s beat ]; do sleep 0.05; done`
	}
	deliver(t, config, instructed(isolationRun("background"), step{"run": script}, step{"say": "done"}))
	requireQuiet(t, filepath.Join(config.Workspace, "beat"))
}
