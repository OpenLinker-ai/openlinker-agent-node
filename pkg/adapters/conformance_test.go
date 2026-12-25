//go:build darwin || linux

package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexrpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type situation struct {
	code      string
	codex     string
	claude    string
	steps     []step
	arguments []string
	reply     http.HandlerFunc
}

const (
	unfinishedAnswer = "unfinished text"
	privateContent   = "private content"
)

func answering(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "the service declined")
	}
}

func connectionFailure(status any) any {
	return map[string]any{"httpConnectionFailed": map[string]any{"httpStatusCode": status}}
}

var (
	askModel = step{"model": step{"strict": true}}
	healthy  = situation{
		codex: "standard", claude: claudeFixtureLines(claudeFixtureInit, `{"type":"result","subtype":"success","result":"provider answer","session_id":"fixture-session"}`),
		steps: []step{{"say": "provider answer"}},
	}
	failures = map[string]situation{
		"login refused": {
			code: "PROVIDER_AUTH_FAILED", codex: providertest.FailedCodexTurn(connectionFailure(401), "declined"),
			claude: claudeFailure("authentication_failed", "Failed to authenticate"), reply: answering(401), steps: []step{{"say": unfinishedAnswer}, askModel},
		},
		"usage limit": {
			code: "PROVIDER_USAGE_LIMITED", codex: providertest.FailedCodexTurn("usageLimitExceeded", "declined"),
			claude: claudeFailure("rate_limit", "API Error: Request rejected (429)"), reply: answering(429), steps: []step{{"say": unfinishedAnswer}, askModel},
		},
		"no credit": {
			code: "PROVIDER_USAGE_LIMITED", codex: providertest.FailedCodexTurn(connectionFailure(402), "declined"),
			claude: claudeFailure("billing_error", "Credit balance is too low"), reply: answering(402), steps: []step{{"say": unfinishedAnswer}, askModel},
		},
		"service down": {
			code: "PROVIDER_UNREACHABLE", codex: providertest.FailedCodexTurn(connectionFailure(503), "declined"),
			claude: claudeFailure("server_error", "API Error: 503"), reply: answering(503), steps: []step{{"say": unfinishedAnswer}, askModel},
		},
		"no answer": {
			code: "PROVIDER_INCOMPLETE", codex: "no-answer",
			claude: claudeFixtureLines(claudeFixtureInit, `{"type":"result","subtype":"success","result":" ","session_id":"fixture-session"}`), steps: []step{{"think": "only a thought"}},
		},
		"broken protocol": {
			code: "PROVIDER_PROTOCOL_ERROR", codex: "malformed", claude: claudeFixtureLines(claudeFixtureInit, "not a message"), steps: []step{{"raw": "not a message"}},
		},
		"never starts": {
			code: "PROVIDER_UNRESPONSIVE", codex: "silent", claude: "sleep 30\n", arguments: []string{"--hang", "initialize"},
		},
	}
	displayNames = map[string]string{"codex": "Codex", "claude": "Claude Code", "acp": "Fixture Agent"}
)

type conformingAgent struct {
	provider string
	config   ProviderConfig
}

func newConformingAgent(t *testing.T, provider string, isolated bool) *conformingAgent {
	t.Helper()
	agent := &conformingAgent{provider: provider}
	switch {
	case provider == "acp" && isolated:
		agent.config = agentConfig(t, "https://model.invalid")
	case provider == "acp":
		agent.config = unisolatedAgentConfig(t, "https://model.invalid")
	default:
		agent.config = isolationConfig(t, provider)
		agent.config.Bin = filepath.Join(t.TempDir(), provider)
		if !isolated {
			agent.config = withoutIsolation(t, agent.config)
		}
	}
	agent.config.Model = "fixture-model"
	return agent
}

func (agent *conformingAgent) behave(t *testing.T, now situation, run RunContext) RunContext {
	t.Helper()
	switch agent.provider {
	case "acp":
		agent.config.ACPAgent = fixtureDefinition(t, newModelService(t, now.reply).URL, now.arguments...)
		return instructed(run, now.steps...)
	case "codex":
		agent.program(t, codexFixtureLaunch(t, filepath.Dir(agent.config.Bin), now.codex))
	default:
		agent.program(t, `cat >> "$0.tasks"`+"\n"+now.claude)
	}
	return run
}

func (agent *conformingAgent) program(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(agent.config.Bin, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
}

func (agent *conformingAgent) receivedTasks(t *testing.T) int {
	t.Helper()
	record := agent.config.Bin + ".tasks"
	switch agent.provider {
	case "acp":
		record = sessionFile(t, agent.config, "rpc.log")
	case "codex":
		record = filepath.Join(filepath.Dir(agent.config.Bin), "fixture.trace.requests")
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "OpenLinker run context:")
}

func (agent *conformingAgent) serve(t *testing.T, now situation, run RunContext) (openlinker.RuntimeResult, error) {
	t.Helper()
	run = agent.behave(t, now, run)
	return runAgent(t, agent.config, run)
}

func (agent *conformingAgent) deliver(t *testing.T, conversation string) map[string]any {
	t.Helper()
	result, err := agent.serve(t, healthy, isolationRun(conversation))
	if err != nil || result.Error != nil || result.Status != "success" {
		t.Fatalf("no delivery: %v %q %+v", err, result.Status, result.Error)
	}
	want := []openlinker.RuntimeEvent{{EventType: "run.message.delta", Payload: map[string]any{"text": "provider answer"}}}
	if !reflect.DeepEqual(result.Events, want) {
		t.Fatalf("the answer was not published once: %+v", result.Events)
	}
	return result.Output.(map[string]any)
}

func requireFailure(t *testing.T, agent *conformingAgent, result openlinker.RuntimeResult, err error, code string) {
	t.Helper()
	if err != nil || result.Status != "failed" || result.Error == nil || result.Error.Code != code {
		t.Fatalf("want %s, got %v %q %+v", code, err, result.Status, result.Error)
	}
	if result.Output != nil || len(result.Events) != 0 {
		t.Fatalf("a failed order delivered something: %+v %+v", result.Output, result.Events)
	}
	message := result.Error.Message
	if !strings.Contains(message, displayNames[agent.provider]) || len(message) > 500 {
		t.Errorf("the message does not explain whose problem it is: %q", message)
	}
	for _, text := range []string{unfinishedAnswer, "provider answer"} {
		if strings.Contains(message, text) {
			t.Errorf("the message carries an unfinished answer: %q", message)
		}
	}
	requireCleanMessage(t, agent.config, message)
}

func TestEveryAdapterReportsResultsTheSameWay(t *testing.T) {
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		agent := newConformingAgent(t, provider, isolated)
		first := agent.deliver(t, "conversation")
		fields := map[string]any{
			"handled_by": provider, "summary": "provider answer",
			provider + "_model": "fixture-model", provider + "_session_reuse": true,
			provider + "_session_resumed": false, provider + "_session_recovered": false,
		}
		if isolated {
			fields["session_isolation"] = "native"
		} else if claimed, present := first["session_isolation"]; present {
			t.Errorf("an order without isolation claims %v", claimed)
		}
		for field, want := range fields {
			if got, present := first[field]; !present || got != want {
				t.Errorf("%s = %v, want %v", field, got, want)
			}
		}
		second, other := agent.deliver(t, "conversation"), agent.deliver(t, "another conversation")
		if second[provider+"_session_resumed"] != true || second[provider+"_session_recovered"] != false || other[provider+"_session_resumed"] != false {
			t.Errorf("continuing: %v, another conversation: %v", second, other)
		}
		hash := provider + "_session_key_hash"
		if text, ok := first[hash].(string); !ok || len(text) != 24 || second[hash] != text || other[hash] == text {
			t.Errorf("session names: %v %v %v", first[hash], second[hash], other[hash])
		}
	})
}

func TestEveryAdapterReportsFailuresTheSameWay(t *testing.T) {
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		for name, failure := range failures {
			if provider == "codex" && !isolated && failure.code == codeUnresponsive {
				continue
			}
			t.Run(name, func(t *testing.T) {
				if failure.code == codeUnresponsive {
					shortenClaudeWaits(t, 2*time.Second)
					shortenStartLimits(t, 2*time.Second)
				}
				agent := newConformingAgent(t, provider, isolated)
				started := time.Now()
				result, err := agent.serve(t, failure, isolationRun("conversation"))
				requireFailure(t, agent, result, err, failure.code)
				if elapsed := time.Since(started); elapsed > 15*time.Second {
					t.Errorf("the failure took %s", elapsed)
				}
				shortenClaudeWaits(t, time.Minute)
				shortenStartLimits(t, time.Minute)
				if again := agent.deliver(t, "conversation"); again[provider+"_session_recovered"] != false {
					t.Errorf("the failure left something behind: %v", again)
				}
			})
		}
	})
}

func TestNoAdapterRevealsItsHostInAFailure(t *testing.T) {
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		prepare := func(t *testing.T) *conformingAgent {
			agent := newConformingAgent(t, provider, isolated)
			agent.config.Env = replaceEnvironment(agent.config.Env, map[string]string{"ANTHROPIC_API_KEY": privateKey, "CODEX_API_KEY": privateKey, "SHOP_TOKEN": privateToken})
			switch provider {
			case "acp":
				agent.config.ACPAPIKey, agent.config.ACPBaseURL = privateKey, privateAddress
			case "codex":
				agent.config.CodexBaseURL = privateAddress
			default:
				agent.config.ClaudeBaseURL = privateAddress
			}
			return agent
		}
		reported := func(t *testing.T, agent *conformingAgent, failure situation) string {
			result, err := agent.serve(t, failure, isolationRun("conversation"))
			if err != nil {
				return err.Error()
			}
			if result.Error == nil {
				t.Fatalf("no failure: %s", jsonObject(result))
			}
			return result.Error.Message
		}
		for name, kind := range map[string]struct {
			code   int
			codex  any
			claude string
		}{
			"login refused": {401, connectionFailure(401), "authentication_failed"},
			"usage limit":   {429, "usageLimitExceeded", "rate_limit"},
			"service down":  {503, connectionFailure(503), "server_error"},
			"unexplained":   {-32603, "other", "unknown"},
		} {
			words := func(text string) situation {
				return situation{
					codex: providertest.FailedCodexTurn(kind.codex, text), claude: claudeFailure(kind.claude, text),
					steps: []step{{"fail": step{"code": kind.code, "message": text}}},
				}
			}
			t.Run(name, func(t *testing.T) {
				agent := prepare(t)
				home := environmentValue(agent.config.Env, "HOME")
				message := reported(t, agent, words("cannot use "+privateKey+" at https://llm.seller.example/private-tenant/v1, see "+home+"/settings"))
				requireNothingPrivate(t, agent.config, message)
				if want := "cannot use [key] at [model service]/v1, see ~/settings"; provider != "codex" && !strings.Contains(message, want) {
					t.Errorf("the message misses %q: %s", want, message)
				}
			})
			t.Run(name+" in many words", func(t *testing.T) {
				agent := prepare(t)
				message := reported(t, agent, words(strings.Repeat(privateKey+" "+privateToken+" ", 30)))
				requireNothingPrivate(t, agent.config, message)
				_, repeated, _ := strings.Cut(message, "[key]")
				if provider != "codex" && (repeated == "" || strings.Trim(repeated, "[key]… ") != "") {
					t.Errorf("the message does not repeat what the client said, or shows a part of the key: %s", message)
				}
			})
		}
		t.Run("more words than are read", func(t *testing.T) {
			agent, password := prepare(t), "door"
			for number := range 800 {
				password += fmt.Sprintf(" door-%d", number)
			}
			agent.config.Env = append(agent.config.Env, "SHOP_PASSWORD="+password)
			text := strings.Repeat(password+" ", maxProviderDiagnosticBytes/len(password)+1)
			message := reported(t, agent, situation{
				codex: providertest.FailedCodexTurn("other", text), claude: claudeFailure("unknown", text),
				steps: []step{{"fail": step{"code": -32603, "message": text}}},
			})
			if strings.Contains(message, "door") || provider != "codex" && strings.Count(message, "[key]") < 5 {
				t.Errorf("the message does not repeat what the client said, or shows a part of the password: %s", message)
			}
		})
		t.Run("program missing", func(t *testing.T) {
			agent := prepare(t)
			agent.behave(t, healthy, isolationRun("conversation"))
			agent.config.Bin = filepath.Join(environmentValue(agent.config.Env, "HOME"), "tools", provider)
			result, err := runAgent(t, agent.config, isolationRun("conversation"))
			if err == nil {
				t.Fatalf("a missing program is no failure: %s", jsonObject(result))
			}
			requireNothingPrivate(t, agent.config, err.Error())
		})
	})
}

func TestEveryAdapterIsTriedBeforeItIsReady(t *testing.T) {
	for _, provider := range isolatedProviders {
		t.Run(provider, func(t *testing.T) {
			broken, _ := newCheckedClient(t, provider, "refuses")
			if err := CheckSessionIsolation(t.Context(), broken); err == nil {
				t.Error("a client that cannot run a command in its sandbox counts as ready")
			}
			requireNoSessions(t, broken)
			config, client := newCheckedClient(t, provider, "confined")
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Fatal(err)
			}
			requireNoSessions(t, config)
			for _, update := range []struct{ mode, code string }{{"", ""}, {"refuses", "SESSION_ISOLATION_UNVERIFIED"}, {"confined", ""}} {
				if update.mode != "" {
					client.install(update.mode)
				}
				result, err := runAgent(t, config, isolationRun("updated"))
				if err != nil || update.code == "" && result.Status != "success" || update.code != "" && (result.Error == nil || result.Error.Code != update.code || result.Output != nil) {
					t.Fatalf("after the update %q: %v %+v %+v", update.mode, err, result, result.Error)
				}
			}
		})
	}
}

func TestAFailedCleanupIsNeverHiddenBehindAnotherCause(t *testing.T) {
	for _, cause := range []error{codexturn.ErrAuthentication, codexturn.ErrUsageLimit, codexturn.ErrServiceUnavailable, codexturn.ErrUnresponsive, codexturn.ErrNoAnswer, codexturn.ErrResponseMessageLimit, codexrpc.ProtocolError("broken")} {
		result, err := codexFailure(errors.Join(cause, codexturn.ErrProcessCleanup))
		if !IsCleanupFailure(err) || result.Error != nil {
			t.Errorf("%v: %v %+v", cause, err, result.Error)
		}
	}
}

func TestEveryAdapterKeepsAConversationAcrossAFailure(t *testing.T) {
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		agent := newConformingAgent(t, provider, isolated)
		agent.deliver(t, "conversation")
		result, err := agent.serve(t, failures["usage limit"], isolationRun("conversation"))
		requireFailure(t, agent, result, err, "PROVIDER_USAGE_LIMITED")
		if again := agent.deliver(t, "conversation"); again[provider+"_session_resumed"] != true {
			t.Errorf("the conversation was lost: %v", again)
		}
	})
}

var usesATool = situation{
	codex: "standard",
	claude: claudeFixtureLines(claudeFixtureInit,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"`+privateContent+`","name":"WebSearch","input":{"query":"`+privateContent+`"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"`+privateContent+`","content":"`+privateContent+`"}]}}`,
		`{"type":"result","subtype":"success","result":"provider answer","session_id":"fixture-session"}`),
	steps: []step{{"think": privateContent}, {"tool": "fetch"}, {"say": "provider answer"}},
}

func requireToolProgress(t *testing.T, provider, tool string, events *recordedEvents) {
	t.Helper()
	var tools, want []any
	for _, event := range events.of("run.status.changed") {
		if event.(map[string]any)["tool_kind"] == tool {
			tools = append(tools, event)
		}
	}
	for _, phase := range []string{"started", "completed"} {
		want = append(want, map[string]any{"provider": provider, "status": "provider_tool_" + phase, "phase": phase, "tool_kind": tool})
	}
	if !reflect.DeepEqual(tools, want) {
		t.Errorf("tool progress %v", tools)
	}
}

func TestEveryAdapterReportsProgressTheSameWay(t *testing.T) {
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		agent, events := newConformingAgent(t, provider, isolated), &recordedEvents{}
		run := isolationRun("progress")
		run.Emit = events.record
		if result, err := agent.serve(t, usesATool, run); err != nil || result.Error != nil {
			t.Fatalf("%v %+v", err, result.Error)
		}
		started := []any{map[string]any{"text": displayNames[provider] + " is processing the task."}}
		if got := events.of("run.message.delta"); !reflect.DeepEqual(got, started) {
			t.Errorf("start was announced as %v", got)
		}
		requireToolProgress(t, provider, "web_search", events)
		if raw, _ := json.Marshal(events.values); strings.Contains(string(raw), "private") {
			t.Errorf("an event carries content: %s", raw)
		}
	})
}

func TestEveryAdapterDeliversHoweverSlowlyItsProgressIsStored(t *testing.T) {
	const slow = 3 * time.Second
	talksAndLeaves := situation{codex: "chatty", claude: usesATool.claude, steps: append(slices.Clone(usesATool.steps), step{"leave": true})}
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		agent, events := newConformingAgent(t, provider, isolated), &recordedEvents{}
		run := isolationRun("slow progress")
		var stalled atomic.Bool
		run.Emit = func(kind string, payload any) error {
			if payload.(map[string]any)["tool_kind"] == "web_search" && stalled.CompareAndSwap(false, true) {
				time.Sleep(slow)
			}
			return events.record(kind, payload)
		}
		started := time.Now()
		result, err := agent.serve(t, talksAndLeaves, run)
		if err != nil || result.Error != nil || result.Output.(map[string]any)["summary"] != "provider answer" {
			t.Fatalf("the answer was lost: %v %+v", err, result.Error)
		}
		if elapsed := time.Since(started); elapsed < slow {
			t.Errorf("the order was finished after %s, before its progress was stored", elapsed)
		}
		requireToolProgress(t, provider, "web_search", events)
	})
}

func TestAStoppedOrderDoesNotWaitForTheRestOfItsProgress(t *testing.T) {
	const tools, slow = 50, 200 * time.Millisecond
	busy := situation{
		codex: "cancel-busy",
		claude: claudeFixtureLines(slices.Repeat([]string{
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"call","name":"WebSearch"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"call"}]}}`,
		}, tools)...) + "exec /bin/sleep 30\n",
		steps: append(slices.Repeat([]step{{"tool": "fetch"}}, tools), step{"wait": true}),
	}
	reasons := map[string]struct {
		prepare func(*ProviderConfig)
		stop    func(cancel func(), config ProviderConfig) error
		ended   func(openlinker.RuntimeResult, error) bool
	}{
		"canceled": {
			stop:  func(cancel func(), _ ProviderConfig) error { cancel(); return nil },
			ended: func(_ openlinker.RuntimeResult, err error) bool { return errors.Is(err, context.Canceled) },
		},
		"out of time": {
			prepare: func(config *ProviderConfig) { config.Timeout = 3 * time.Second },
			ended: func(_ openlinker.RuntimeResult, err error) bool {
				return err != nil && strings.HasSuffix(err.Error(), "timed out after 3s")
			},
		},
		"too large": {
			prepare: func(config *ProviderConfig) { config.SessionIsolation.Limits.MaxDiskBytes = 2 << 20 },
			stop: func(_ func(), config ProviderConfig) error {
				workspaces, err := filepath.Glob(filepath.Join(config.SessionIsolation.Root, "*", "data", "workspace"))
				if err != nil || len(workspaces) != 1 {
					return errors.New("the workspace of the order was not found")
				}
				return os.WriteFile(filepath.Join(workspaces[0], "large"), make([]byte, 8<<20), 0o600)
			},
			ended: func(result openlinker.RuntimeResult, _ error) bool {
				return result.Error != nil && result.Error.Code == "RESOURCE_LIMIT_EXCEEDED"
			},
		},
	}
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		for name, reason := range reasons {
			if name == "too large" && !isolated {
				continue
			}
			agent := newConformingAgent(t, provider, isolated)
			if reason.prepare != nil {
				reason.prepare(&agent.config)
			}
			run := agent.behave(t, busy, isolationRun(name))
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var stored atomic.Int64
				stopped := make(chan error, 1)
				run.Emit = func(kind string, _ any) error {
					time.Sleep(slow)
					if kind == "run.status.changed" && stored.Add(1) == 1 && reason.stop != nil {
						stopped <- reason.stop(cancel, agent.config)
					}
					return nil
				}
				runner, err := NewProvider(agent.config)
				if err != nil {
					t.Fatal(err)
				}
				result, err := runner.Run(ctx, run)
				before := stored.Load()
				if !reason.ended(result, err) {
					t.Fatalf("the order ended with %v %+v", err, result)
				}
				if before > tools {
					t.Errorf("%d of %d steps were stored before the order ended", before, 2*tools)
				}
				if reason.stop != nil {
					if err := <-stopped; err != nil {
						t.Error(err)
					}
				}
				time.Sleep(3 * slow)
				if after := stored.Load(); after != before {
					t.Errorf("%d steps were stored after the order had ended", after-before)
				}
			})
		}
	})
}

func TestEveryAdapterStopsWhenAnOrderIsCanceled(t *testing.T) {
	const busy = "(while :; do date +%s%N > beat; /bin/sleep 0.05; done) &\nwhile [ ! -s beat ]; do /bin/sleep 0.01; done\nwait"
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		var config ProviderConfig
		if isolated {
			_, config = supervisedProvider(t, provider, busy, sessionsandbox.Limits{})
		} else {
			config = unsupervisedConfig(t, provider, busy)
		}
		agent, err := NewProvider(config)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type outcome struct {
			result openlinker.RuntimeResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := agent.Run(ctx, isolationRun("canceled"))
			done <- outcome{result, err}
		}()
		beat := sessionFile(t, config, "beat")
		started := time.Now()
		cancel()
		got := <-done
		if !errors.Is(got.err, context.Canceled) || IsCleanupFailure(got.err) || got.result.Error != nil || got.result.Output != nil {
			t.Fatalf("cancellation became %v %+v", got.err, got.result)
		}
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Errorf("stopping took %s", elapsed)
		}
		requireQuiet(t, beat)
	})
}

type cancelingInput struct {
	value  any
	cancel context.CancelFunc
}

func (input cancelingInput) MarshalJSON() ([]byte, error) {
	input.cancel()
	return json.Marshal(input.value)
}

func TestNoAdapterHandsOverAnOrderThatIsAlreadyCanceled(t *testing.T) {
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		agent := newConformingAgent(t, provider, isolated)
		agent.deliver(t, "conversation")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		run := agent.behave(t, healthy, isolationRun("conversation"))
		run.Input = cancelingInput{run.Input, cancel}
		runner, err := NewProvider(agent.config)
		if err != nil {
			t.Fatal(err)
		}
		if result, err := runner.Run(ctx, run); !errors.Is(err, context.Canceled) || result.Error != nil || result.Output != nil {
			t.Errorf("cancellation became %v %s", err, jsonObject(result))
		}
		if got := agent.receivedTasks(t); got != 1 {
			t.Errorf("the client received %d tasks, but only one order was not canceled before", got)
		}
		if again := agent.deliver(t, "conversation"); again[provider+"_session_resumed"] != true || agent.receivedTasks(t) != 2 {
			t.Errorf("the conversation did not go on: %v", again)
		}
	})
}

var (
	neverEnds  = situation{codex: "cancel", claude: claudeFixtureLines(claudeFixtureInit) + "sleep 30\n", steps: []step{{"wait": true}}}
	limitNames = map[string]string{"codex": "Codex", "claude": "Claude", "acp": "Fixture Agent"}
)

func TestEveryAdapterEndsAtItsTimeLimit(t *testing.T) {
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		agent := newConformingAgent(t, provider, isolated)
		agent.config.Timeout = 2 * time.Second
		result, err := agent.serve(t, neverEnds, isolationRun("slow"))
		if err == nil || err.Error() != limitNames[provider]+" timed out after 2s" || result.Status != "" {
			t.Fatalf("%v %s", err, jsonObject(result))
		}
	})
}

func TestEveryAdapterWithoutIsolationLeavesTheQueueWhenItsOrderEnds(t *testing.T) {
	const untilFinished = "echo order >> orders\nwhile [ ! -e finish ]; do /bin/sleep 0.01; done"
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			config := unsupervisedConfig(t, name, untilFinished)
			run := instructed(isolationRun("queued"), step{"say": "final answer"})
			serve := func(ctx context.Context, limit time.Duration) <-chan error {
				limited := config
				limited.Timeout = limit
				provider, err := NewProvider(limited)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					result, err := provider.Run(ctx, run)
					if err == nil && result.Error != nil {
						err = errors.New(result.Error.Message)
					}
					done <- err
				}()
				return done
			}
			started := func() int {
				raw, _ := os.ReadFile(filepath.Join(config.Workspace, "orders"))
				return strings.Count(string(raw), "order")
			}
			first := serve(context.Background(), config.Timeout)
			for deadline := time.Now().Add(20 * time.Second); started() == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the first order never started")
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(300*time.Millisecond, cancel)
			for cause, queued := range map[string]<-chan error{context.Canceled.Error(): serve(ctx, config.Timeout), limitNames[name] + " timed out after 1s": serve(context.Background(), time.Second)} {
				select {
				case err := <-queued:
					if err == nil || err.Error() != cause {
						t.Errorf("a queued order that ended with %q became %v", cause, err)
					}
				case <-time.After(5 * time.Second):
					t.Errorf("a queued order that ended with %q still waits for the earlier one", cause)
				}
			}
			select {
			case err := <-first:
				t.Errorf("the first order ended together with the ones that waited for it: %v", err)
			default:
			}
			if err := os.WriteFile(filepath.Join(config.Workspace, "finish"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := <-first; err != nil {
				t.Fatalf("the first order did not deliver: %v", err)
			}
			if next := deliver(t, config, run); next[name+"_session_resumed"] != true || started() != 2 {
				t.Errorf("the client received %d orders, and the last one did not go on with the first: %v", started(), next)
			}
		})
	}
}

func TestEveryAdapterCountsTheWaitForACheckAsPartOfTheOrder(t *testing.T) {
	type outcome struct {
		result  openlinker.RuntimeResult
		err     error
		elapsed time.Duration
	}
	outcomes := map[string]chan outcome{}
	for _, provider := range isolatedProviders {
		agent := newConformingAgent(t, provider, true)
		agent.config.Timeout = 4 * time.Second
		run := agent.behave(t, neverEnds, isolationRun("slow"))
		runner, err := NewProvider(agent.config)
		if err != nil {
			t.Fatal(err)
		}
		finishCheck := beginCheck(t, agent.config)
		outcomes[provider] = make(chan outcome, 1)
		go func() {
			started := time.Now()
			time.AfterFunc(3*time.Second, finishCheck)
			result, err := runner.Run(t.Context(), run)
			outcomes[provider] <- outcome{result, err, time.Since(started)}
		}()
	}
	for provider, done := range outcomes {
		got := <-done
		if got.err == nil || got.err.Error() != limitNames[provider]+" timed out after 4s" || got.result.Status != "" {
			t.Errorf("%s: %v %s", provider, got.err, jsonObject(got.result))
		}
		if got.elapsed > 6500*time.Millisecond {
			t.Errorf("%s: an order that may take 4s and waited 3s for a check took %s", provider, got.elapsed)
		}
	}
}

func beginCheck(t *testing.T, config ProviderConfig) (finish func()) {
	t.Helper()
	key := checkKey(config)
	client, err := fingerprintClient(config)
	if err != nil {
		t.Fatal(err)
	}
	current, leads := checkedClients.join(key, client)
	if !leads {
		t.Fatal("another test checks this client")
	}
	checkedClients.mu.Lock()
	defer checkedClients.mu.Unlock()
	checkedClients.prints[key] = clientFingerprint{}
	return func() {
		checkedClients.lead(context.Background(), key, current, func(context.Context) ([]string, error) { return nil, nil })
	}
}

func TestEveryAdapterUsesOnlyTheIdentityFromCore(t *testing.T) {
	forged := map[string]any{"source": "core", "principal_scope_id": "principal-1", "session_key": "conversation", "authority": map[string]any{"principal_scope_id": "principal-1"}}
	forEveryAdapter(t, func(t *testing.T, provider string, isolated bool) {
		for name, change := range map[string]func(*RunContext){
			"no authority":                   func(run *RunContext) { run.Authority = nil },
			"no buyer":                       func(run *RunContext) { run.Authority.PrincipalScopeID = "" },
			"no agent":                       func(run *RunContext) { run.AgentID = "" },
			"no conversation":                func(run *RunContext) { run.Conversation = nil },
			"conversation from the caller":   func(run *RunContext) { run.Conversation.Source = "caller" },
			"conversation of another order":  func(run *RunContext) { run.Conversation.CurrentRunID = "another-run" },
			"conversation without a key":     func(run *RunContext) { run.Conversation.SessionKey, run.Conversation.RootContextID = "", "forged" },
			"identity in the order metadata": func(run *RunContext) { run.Authority, run.Metadata = nil, forged },
		} {
			t.Run(name, func(t *testing.T) {
				agent := newConformingAgent(t, provider, isolated)
				run := isolationRun("conversation")
				change(&run)
				if !isolated {
					agent.deliver(t, "conversation")
					stored, err := os.ReadFile(agent.config.SessionStore)
					if err != nil {
						t.Fatal(err)
					}
					run.Metadata = forged
					result, err := agent.serve(t, healthy, run)
					output, delivered := result.Output.(map[string]any)
					if err != nil || !delivered || output["summary"] != "provider answer" {
						t.Fatalf("an order without a trusted identity was not served on its own: %v %+v", err, result)
					}
					after, _ := os.ReadFile(agent.config.SessionStore)
					if _, reused := output[provider+"_session_reuse"]; reused || string(after) != string(stored) {
						t.Fatalf("a forged identity reached a conversation: %v", output)
					}
					return
				}
				run.Input = forged
				result, err := runAgent(t, agent.config, run)
				if err == nil || !strings.Contains(err.Error(), "trusted Core") || result.Status != "" {
					t.Fatalf("a forged identity was accepted: %v %+v", err, result)
				}
				if _, err := os.Stat(agent.config.SessionIsolation.Root); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("a forged identity reached stored sessions")
				}
			})
		}
	})
}

func TestTheConformanceTestsCoverEveryIsolatedAdapter(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "acp"} {
		if !slices.Contains(isolatedProviders, provider) || displayNames[provider] == "" {
			t.Errorf("%s is not covered", provider)
		}
	}
	for name, failure := range failures {
		if failure.code == "" || failure.codex == "" || failure.claude == "" || len(failure.steps) == 0 && len(failure.arguments) == 0 {
			t.Errorf("%s is not described for every adapter", name)
		}
	}
}
