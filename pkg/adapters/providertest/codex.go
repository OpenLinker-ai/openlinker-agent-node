// Package providertest shares protocol fixtures and assertions between provider
// implementations. Import it only from _test.go files: callbacks must invoke
// the consuming package's own provider, never another provider implementation.
package providertest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexrpc"
)

// CodexConfig contains only the launch/session inputs exercised by these tests.
// The consumer translates it into its own ProviderConfig.
type CodexConfig struct {
	Bin, Workspace, SessionStore string
	SessionReuse                 bool
	Timeout                      time.Duration
	Env, EnvAllowlist            []string
}

// CodexRun invokes the consumer's own CodexProvider.Run. A nonempty sessionKey
// requests its own ConversationContext; only the returned error is asserted here.
type CodexRun func(ctx context.Context, config CodexConfig, input any, sessionKey string) error

const FixtureThread = "11111111-1111-4111-8111-111111111111"
const FixtureTurn = "turn-1"

func WriteCodexRPCFixture(t *testing.T, path, scenario string) {
	t.Helper()
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "native-home"))
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexport OPENLINKER_CODEX_RPC_FIXTURE_LOG='" + strings.ReplaceAll(path+".trace", "'", "'\\''") + "'\nexport OPENLINKER_CODEX_RPC_FIXTURE='" + scenario + "'\nexec '" + strings.ReplaceAll(executable, "'", "'\\''") + "' -test.run=TestCodexRPCFixtureProcess -- \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

type RPCFixture struct {
	decoder  *json.Decoder
	encoder  *json.Encoder
	mode     string
	scenario string
	log      string
	cwd      string
}

// inputFilePattern finds workspace-relative input files named in a prompt.
var inputFilePattern = regexp.MustCompile(`\.openlinker-inputs/[0-9a-f]{24}/file-[0-9]+(\.[a-z0-9]+)?`)

func StartRPCFixture(scenario string) *RPCFixture {
	f := &RPCFixture{decoder: json.NewDecoder(os.Stdin), encoder: json.NewEncoder(os.Stdout), mode: "new", scenario: scenario, log: os.Getenv("TEST_LOG")}
	if f.log == "" {
		f.log = os.Getenv("OPENLINKER_CODEX_RPC_FIXTURE_LOG")
	}
	f.logFile(".args", strings.Join(os.Args, " ")+"\n", true)
	f.logFile(".proxy", os.Getenv("ALL_PROXY"), false)
	for {
		var message codexrpc.Message
		if f.decoder.Decode(&message) != nil {
			os.Exit(2)
		}
		f.logFile(".requests", string(message.Params)+" "+message.Method+"\n", true)
		if scenario == "silent" || scenario == "silent-thread" && message.Method == "thread/start" {
			io.Copy(io.Discard, os.Stdin)
			os.Exit(0)
		}
		switch message.Method {
		case "initialize":
			if scenario == "slow-start" {
				time.Sleep(time.Second)
			}
			f.reply(message, map[string]any{"userAgent": "fixture"})
		case "initialized":
		case "config/read":
			settings := json.RawMessage(`{"config":{}}`)
			if raw, err := os.ReadFile(strings.TrimSuffix(f.log, ".trace") + ".config"); err == nil {
				settings = raw
			}
			f.reply(message, settings)
		case "plugin/install":
			if !strings.HasPrefix(scenario, "plugin-install") {
				os.Exit(3)
			}
			switch scenario {
			case "plugin-install-failed":
				_ = f.encoder.Encode(codexrpc.Message{ID: message.ID, Error: &codexrpc.Error{Code: -32000, Message: "installation failed"}})
			case "plugin-install-auth":
				f.reply(message, map[string]any{"appsNeedingAuth": []any{map[string]any{"id": "unexpected-app", "name": "unexpected"}}})
			default:
				f.reply(message, map[string]any{"appsNeedingAuth": []any{}})
			}
		case "thread/start", "thread/resume":
			var thread struct {
				Cwd *string `json:"cwd"`
			}
			if json.Unmarshal(message.Params, &thread) == nil && thread.Cwd != nil {
				f.cwd = *thread.Cwd
			}
			if message.Method == "thread/resume" {
				f.mode = "resume"
				if scenario == "missing" || scenario == "bad-resume" {
					diagnostic := "no rollout found for thread id " + FixtureThread
					if scenario == "bad-resume" {
						diagnostic = "invalid sandbox"
					}
					_ = f.encoder.Encode(codexrpc.Message{ID: message.ID, Error: &codexrpc.Error{Code: -32600, Message: diagnostic}})
					continue
				}
			}
			f.reply(message, map[string]any{"thread": map[string]any{"id": FixtureThread}})
		case "turn/start":
			var params codexrpc.TurnStartParams
			if json.Unmarshal(message.Params, &params) != nil || len(params.Input) == 0 || params.Input[0].Type != "text" || params.Input[0].Text == nil {
				os.Exit(2)
			}
			// Later inputs may only be local images; record what this turn could read.
			for _, extra := range params.Input[1:] {
				if extra.Type != "localImage" || extra.Path == nil || extra.Text != nil || extra.Url != nil {
					os.Exit(2)
				}
				data, err := os.ReadFile(*extra.Path)
				f.logFile(".images", fmt.Sprintf("%s %d %t\n", *extra.Path, len(data), err == nil), true)
			}
			prompt := *params.Input[0].Text
			// Record whether input files named in the prompt are readable now.
			for _, relative := range inputFilePattern.FindAllString(prompt, -1) {
				data, err := os.ReadFile(filepath.Join(f.cwd, relative))
				info, statErr := os.Stat(filepath.Join(f.cwd, relative))
				mode := ""
				if statErr == nil {
					mode = info.Mode().Perm().String()
				}
				f.logFile(".files", fmt.Sprintf("%s %d %t %s\n", relative, len(data), err == nil, mode), true)
			}
			f.logFile(".prompt", prompt, false)
			f.logFile("."+f.mode+".prompt", prompt, false)
			f.event("turn/started", map[string]any{"threadId": FixtureThread, "turn": map[string]any{"id": FixtureTurn, "status": "inProgress", "items": []any{}}})
			if scenario != "cancel-before-reply" {
				f.reply(message, map[string]any{"turn": map[string]any{"id": FixtureTurn, "status": "inProgress", "items": []any{}}})
			}
			f.logFile(".started", "yes", false)
			return f
		default:
			os.Exit(3)
		}
	}
}
func (f *RPCFixture) reply(request codexrpc.Message, value any) {
	raw, _ := json.Marshal(value)
	_ = f.encoder.Encode(codexrpc.Message{ID: request.ID, Result: raw})
}
func (f *RPCFixture) event(method string, value any) {
	raw, _ := json.Marshal(value)
	_ = f.encoder.Encode(codexrpc.Message{Method: method, Params: raw})
}
func (f *RPCFixture) logFile(suffix, text string, appendFile bool) {
	if f.log == "" {
		return
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if appendFile {
		flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	}
	file, err := os.OpenFile(f.log+suffix, flags, 0o600)
	if err == nil {
		_, _ = file.WriteString(text)
		_ = file.Close()
	}
}
func (f *RPCFixture) item(method string, item map[string]any) {
	f.event(method, map[string]any{"threadId": FixtureThread, "turnId": FixtureTurn, "item": item})
}
func (f *RPCFixture) search(method, status string) {
	f.item(method, map[string]any{"id": "tool", "type": "webSearch", "query": "private query must not be emitted", "status": status})
}
func FailedCodexTurn(info any, message string) string {
	raw, err := json.Marshal(map[string]any{"message": message, "codexErrorInfo": info, "additionalDetails": nil})
	if err != nil {
		panic(err)
	}
	return failedTurnPrefix + base64.StdEncoding.EncodeToString(raw)
}

const failedTurnPrefix = "failed-turn:"

func (f *RPCFixture) Finish(answer string) {
	if f.scenario != "no-answer" {
		f.item("item/completed", map[string]any{"id": "final", "type": "agentMessage", "phase": "final_answer", "text": answer})
	}
	turn := map[string]any{"id": FixtureTurn, "status": "completed", "items": []any{}}
	if encoded, failed := strings.CutPrefix(f.scenario, failedTurnPrefix); failed {
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			os.Exit(2)
		}
		turn["status"], turn["error"] = "failed", json.RawMessage(raw)
	}
	switch f.scenario {
	case "failed":
		turn["status"] = "failed"
	case "unknown-status":
		turn["status"] = "somethingNew"
	case "slow-turn":
		time.Sleep(3500 * time.Millisecond)
	}
	f.event("turn/completed", map[string]any{"threadId": FixtureThread, "turn": turn})
	io.Copy(io.Discard, os.Stdin)
	if f.scenario == "shutdown-drain" {
		// A final large notification arrives only after the shutdown request.
		// The reader must finish consuming it before Wait closes StdoutPipe.
		f.event("fixture/shutdown", map[string]any{"padding": strings.Repeat("x", 512<<10)})
	}
	if f.scenario == "shutdown-malformed" {
		_, _ = os.Stdout.WriteString("not-json\n")
	}
	if f.scenario == "shutdown-hang" {
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

// FixtureContinuationTurn is the second turn a max_messages continuation starts.
const FixtureContinuationTurn = "turn-2"

// continueAfterMessageLimit serves the one follow-up turn on the same thread.
// Scenarios: -success completes it, -limit stops it at the message limit
// again, -cancel leaves it running until interrupted.
func (f *RPCFixture) continueAfterMessageLimit(request codexrpc.Message) {
	var params codexrpc.TurnStartParams
	if json.Unmarshal(request.Params, &params) != nil || params.ThreadID != FixtureThread || len(params.Input) != 1 || params.Input[0].Text == nil {
		os.Exit(2)
	}
	f.logFile(".continuation.prompt", *params.Input[0].Text, false)
	turn := map[string]any{"id": FixtureContinuationTurn, "status": "inProgress", "items": []any{}}
	f.event("turn/started", map[string]any{"threadId": FixtureThread, "turn": turn})
	f.reply(request, map[string]any{"turn": turn})
	item := func(value map[string]any) {
		f.event("item/completed", map[string]any{"threadId": FixtureThread, "turnId": FixtureContinuationTurn, "item": value})
	}
	// A late item from the stopped turn must not become this Run's answer.
	f.item("item/completed", map[string]any{"type": "agentMessage", "phase": "final_answer", "text": "stale first-turn answer"})
	switch f.scenario {
	case "message-limit-continue-success":
		item(map[string]any{"type": "agentMessage", "phase": "commentary", "text": "commentary"})
		item(map[string]any{"type": "agentMessage", "phase": "final_answer", "text": "continued answer"})
		f.event("turn/completed", map[string]any{"threadId": FixtureThread, "turn": map[string]any{"id": FixtureContinuationTurn, "status": "completed", "items": []any{}}})
	case "message-limit-continue-limit":
		item(map[string]any{"type": "agentMessage", "phase": "final_answer", "text": "partial must not be returned as success"})
		f.event("error", map[string]any{"threadId": FixtureThread, "turnId": FixtureContinuationTurn, "willRetry": false,
			"error": map[string]any{"message": "private continuation Incomplete response returned, reason: max_messages"}})
	case "message-limit-continue-failed":
		f.event("turn/completed", map[string]any{"threadId": FixtureThread, "turn": map[string]any{"id": FixtureContinuationTurn, "status": "failed", "items": []any{}}})
	case "message-limit-continue-cancel":
		f.logFile(".continuation.started", "yes", false)
	default:
		os.Exit(3)
	}
}

func CodexRPCDrainsShutdownBeforeWaiting(t *testing.T, runRPC func(context.Context, string, string) (string, error)) {
	t.Helper()
	for _, scenario := range []string{"shutdown-drain", "shutdown-malformed", "shutdown-hang"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "codex")
			WriteCodexRPCFixture(t, bin, scenario)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			answer, err := runRPC(ctx, bin, dir)
			if scenario == "shutdown-malformed" {
				if err == nil || !strings.Contains(err.Error(), "malformed JSON") {
					t.Fatalf("shutdown protocol error was lost: %v", err)
				}
			} else if err != nil || answer != "provider answer" {
				t.Fatalf("completed turn failed during shutdown: answer=%q err=%v", answer, err)
			}
			if time.Since(start) > 4*time.Second {
				t.Fatal("shutdown exceeded its process-tree kill bound")
			}
		})
	}
}

// Exercise the consuming production RPC entry, not a second provider or a fake
// cancellation implementation. Cancellation must win before workspace/home I/O.
func CodexRPCAlreadyCanceledDoesNotLaunch(t *testing.T, runRPC func(context.Context, string, string) (string, error)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runRPC(ctx, filepath.Join(t.TempDir(), "absent-client"), filepath.Join(t.TempDir(), "absent-workspace"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request reached native preparation: %v", err)
	}
}
func CodexRPCFixtureProcess() {
	scenario := os.Getenv("OPENLINKER_CODEX_RPC_FIXTURE")
	if scenario == "" {
		return
	}
	if codexRPCDescendantFixture(scenario) {
		return
	}
	f := StartRPCFixture(scenario)
	if scenario == "retry-diagnostics" {
		private := "Bearer synthetic-secret https://private.invalid/request user prompt "
		known := private + "stream disconnected before completion: Incomplete response returned, reason: max_messages"
		notify := func(thread, turn string, retry bool, message, details string) {
			f.event("error", map[string]any{"threadId": thread, "turnId": turn, "willRetry": retry,
				"error": map[string]any{"message": message, "additionalDetails": details}})
		}
		notify("other-thread", FixtureTurn, true, known, private)
		notify(FixtureThread, "other-turn", true, known, private)
		notify(FixtureThread, FixtureTurn, false, private, private)
		notify(FixtureThread, FixtureTurn, true, private, private)
		notify(FixtureThread, FixtureTurn, true, known+"_private", private)
		f.Finish("provider answer")
	}
	if strings.HasPrefix(scenario, "message-limit") {
		if f.mode == "resume" {
			if scenario == "message-limit-shutdown-flush" {
				data, err := os.ReadFile(f.log + ".rollout")
				if err != nil || string(data) != "completed-tool" {
					os.Exit(4)
				}
			}
			f.Finish("provider answer")
		}
		if scenario == "message-limit-shutdown-flush" {
			f.logFile(".tool-effects", "completed-tool\n", true)
		}
		known := "private prompt Bearer synthetic-secret https://private.invalid Incomplete response returned, reason: max_messages"
		message, details := known, ""
		if strings.Contains(scenario, "details") {
			message, details = "private diagnostic", known
		}
		notify := func(thread, turn string) {
			f.event("error", map[string]any{"threadId": thread, "turnId": turn, "willRetry": !strings.Contains(scenario, "terminal"), "error": map[string]any{"message": message, "additionalDetails": details}})
		}
		notify("other-thread", FixtureTurn)
		notify(FixtureThread, "other-turn")
		f.item("item/completed", map[string]any{"type": "agentMessage", "phase": "final_answer", "text": "partial must not be returned as success"})
		// Stop latency is measured from here, excluding fixture process launch.
		f.logFile(".limit-sent", strconv.FormatInt(time.Now().UnixNano(), 10), false)
		notify(FixtureThread, FixtureTurn)
	}
	if scenario == "cancel-busy" {
		for range 50 {
			f.search("item/started", "inProgress")
			f.search("item/completed", "completed")
		}
	}
	if strings.HasPrefix(scenario, "cancel") || strings.HasPrefix(scenario, "message-limit") {
		if scenario == "cancel-ignore" || scenario == "message-limit-ignore" {
			io.Copy(io.Discard, os.Stdin)
			os.Exit(0)
		}
		for {
			var message codexrpc.Message
			if f.decoder.Decode(&message) != nil {
				if scenario == "message-limit-shutdown-flush" {
					// A completed tool may still be awaiting a rollout write when
					// the client acknowledges interruption. EOF lets it flush.
					time.Sleep(80 * time.Millisecond)
					f.logFile(".rollout", "completed-tool", false)
				}
				if scenario == "message-limit-shutdown-hang" {
					time.Sleep(30 * time.Second)
				}
				os.Exit(0)
			}
			if message.Method == "turn/interrupt" {
				f.logFile(".interrupt", string(message.Params), false)
				f.logFile(".interrupts", string(message.Params)+"\n", true)
				var params codexrpc.TurnInterruptParams
				_ = json.Unmarshal(message.Params, &params)
				f.reply(message, map[string]any{})
				f.event("turn/completed", map[string]any{"threadId": FixtureThread, "turn": map[string]any{"id": params.TurnID, "status": "interrupted", "items": []any{}}})
			}
			if message.Method == "turn/start" && strings.HasPrefix(scenario, "message-limit-continue") {
				f.continueAfterMessageLimit(message)
			}
		}
	}
	if scenario == "malformed" {
		_, _ = os.Stdout.WriteString("not-json\n")
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if scenario == "overflow" {
		_, _ = os.Stdout.WriteString(strings.Repeat("x", codexrpc.MaxOutputBytes+1))
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	f.search("item/started", "inProgress")
	if scenario == "chatty" {
		for line := range 5000 {
			f.event("item/commandExecution/outputDelta", map[string]any{"threadId": FixtureThread, "turnId": FixtureTurn, "itemId": "tool", "delta": fmt.Sprintln(line)})
			if line%50 == 0 {
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
	if scenario == "progress" {
		for {
			if _, err := os.Stat(f.log + ".release"); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	f.search("item/completed", "completed")
	// Different scopes, nested output, commentary and incomplete messages cannot
	// replace the completed final agent answer.
	f.event("item/completed", map[string]any{"threadId": "wrong", "turnId": FixtureTurn, "item": map[string]any{"type": "agentMessage", "text": "wrong thread"}})
	f.item("item/completed", map[string]any{"type": "mcpToolCall", "result": map[string]any{"type": "agentMessage", "text": "untrusted tool text"}})
	f.item("item/started", map[string]any{"type": "agentMessage", "text": "unfinished"})
	f.item("item/completed", map[string]any{"type": "agentMessage", "phase": "commentary", "text": "commentary"})
	answer := "provider answer"
	if scenario == "ephemeral" {
		answer = "final answer"
	}
	f.Finish(answer)
}

// CodexRPCRetryDiagnostics exercises each consumer's production RPC entry.
// A retry must preserve successful completion without publishing raw diagnostics.
func CodexRPCRetryDiagnostics(t *testing.T, run func(context.Context, string, string, func(string, any) error) (string, error)) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	WriteCodexRPCFixture(t, bin, "retry-diagnostics")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var events []map[string]any
	answer, err := run(ctx, bin, dir, func(kind string, value any) error {
		data, ok := value.(map[string]any)
		if kind == "run.status.changed" && ok && data["status"] == "provider_retrying" {
			events = append(events, data)
		}
		return nil
	})
	base := map[string]any{"provider": "codex", "status": "provider_retrying", "phase": "retrying"}
	if err != nil || answer != "provider answer" || !reflect.DeepEqual(events, []map[string]any{base, base}) {
		t.Fatalf("retry scope, privacy, classification or recovery failed: answer=%q err=%v events=%v", answer, err, events)
	}
}

func CodexRPCCancellationInterruptsScopedTurn(t *testing.T, run CodexRun) {
	t.Helper()
	for _, scenario := range []string{"cancel", "cancel-before-reply", "cancel-ignore"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "codex")
			WriteCodexRPCFixture(t, bin, scenario)
			log := filepath.Join(dir, "calls")
			config := CodexConfig{Bin: bin, Workspace: dir, Env: append(os.Environ(), "TEST_LOG="+log), EnvAllowlist: []string{"TEST_LOG"}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(ctx, config, "task", "") }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(log + ".started"); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("turn not started")
				}
				time.Sleep(5 * time.Millisecond)
			}
			start := time.Now()
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("process tree was not stopped")
			}
			if time.Since(start) > 3*time.Second {
				t.Fatal("unbounded interrupt")
			}
			if scenario != "cancel-ignore" {
				raw, err := os.ReadFile(log + ".interrupt")
				if err != nil || !strings.Contains(string(raw), FixtureTurn) || !strings.Contains(string(raw), FixtureThread) {
					t.Fatalf("interrupt scope: %s %v", raw, err)
				}
			}
		})
	}
}

func CodexRPCFailureDoesNotPersistSession(t *testing.T, run CodexRun) {
	t.Helper()
	for _, scenario := range []string{"failed", "malformed", "overflow"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "codex")
			WriteCodexRPCFixture(t, bin, scenario)
			config := CodexConfig{Bin: bin, Workspace: dir, SessionReuse: true, SessionStore: filepath.Join(dir, "sessions"), Timeout: 5 * time.Second}
			err := run(context.Background(), config, nil, "conversation")
			if err == nil {
				t.Fatal("bad provider succeeded")
			}
			if _, err := os.Stat(config.SessionStore); !os.IsNotExist(err) {
				t.Fatal("failed turn persisted a session")
			}
		})
	}
}

func CodexRPCDoesNotRecoverUnrelatedResumeErrors(t *testing.T, run CodexRun, saveSession func(store, workspace string) error) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	WriteCodexRPCFixture(t, bin, "bad-resume")
	log := filepath.Join(dir, "calls")
	store := filepath.Join(dir, "sessions.json")
	if err := saveSession(store, dir); err != nil {
		t.Fatal(err)
	}
	config := CodexConfig{Bin: bin, Workspace: dir, SessionReuse: true, SessionStore: store, Timeout: 5 * time.Second, Env: append(os.Environ(), "TEST_LOG="+log), EnvAllowlist: []string{"TEST_LOG"}}
	err := run(context.Background(), config, nil, "conversation")
	if err == nil {
		t.Fatal("unrelated -32600 error was recovered")
	}
	raw, _ := os.ReadFile(log + ".requests")
	if strings.Count(string(raw), "thread/resume") != 1 || strings.Contains(string(raw), "thread/start") || strings.Contains(string(raw), "turn/start") {
		t.Fatal("invalid request caused a replacement turn")
	}
}

func CodexRPCResolvesRelativeWorkspaceAndDottedTrustKey(t *testing.T, run CodexRun) {
	t.Helper()
	parent := t.TempDir()
	dir := filepath.Join(parent, "workspace.with.dots")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "codex")
	WriteCodexRPCFixture(t, bin, "standard")
	t.Chdir(dir)
	log := filepath.Join(dir, "calls")
	config := CodexConfig{Bin: bin, Workspace: ".", Timeout: 5 * time.Second, Env: append(os.Environ(), "TEST_LOG="+log), EnvAllowlist: []string{"TEST_LOG"}}
	if err := run(context.Background(), config, "test relative cwd", ""); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(log + ".requests")
	if !strings.Contains(string(raw), `"cwd":`+jsonString(canonical)) {
		t.Fatal("RPC used a relative or differently resolved cwd")
	}
	args, _ := os.ReadFile(log + ".args")
	if !strings.Contains(string(args), "projects={"+jsonString(canonical)+"={trust_level=\"untrusted\"}}") {
		t.Fatal("dotted workspace was not a literal trust key")
	}
}

func jsonString(value string) string { raw, _ := json.Marshal(value); return string(raw) }

// CodexRPCMessageLimitStops covers the consuming RPC entry, including a client
// that ignores interruption and the absence of an event subscriber.
func CodexRPCMessageLimitStops(t *testing.T, run func(context.Context, string, string, func(string, any) error) (string, error), isLimit func(error) bool) {
	t.Helper()
	for _, scenario := range []string{"message-limit", "message-limit-details", "message-limit-terminal", "message-limit-ignore", "message-limit-shutdown-hang"} {
		for _, eventsEnabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/events=%t", scenario, eventsEnabled), func(t *testing.T) {
				dir := t.TempDir()
				bin := filepath.Join(dir, "codex")
				WriteCodexRPCFixture(t, bin, scenario)
				// Launching the fixture re-executes the test binary, which is slow
				// and jittery on shared macOS runners. The request deadline only
				// bounds the whole run; promptness is measured from the limit.
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				var events []map[string]any
				var emit func(string, any) error
				if eventsEnabled {
					emit = func(kind string, value any) error {
						if kind == "run.status.changed" {
							if data, ok := value.(map[string]any); ok {
								events = append(events, data)
							}
						}
						return nil
					}
				}
				answer, err := run(ctx, bin, dir, emit)
				returned := time.Now()
				if !isLimit(err) || answer != "" {
					t.Fatalf("message limit did not stop: answer=%q err=%v", answer, err)
				}
				raw, readErr := os.ReadFile(bin + ".trace.limit-sent")
				sent, parseErr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
				if readErr != nil || parseErr != nil {
					t.Fatal("fixture did not record when it sent the limit", readErr, parseErr)
				}
				// Bounded interrupt (1.5s) plus shutdown grace (0.5s) and kill; a
				// regression waits for the fixture's 30s hang or the deadline.
				if stop := returned.Sub(time.Unix(0, sent)); stop > 3*time.Second {
					t.Fatalf("message limit did not stop promptly: %s after the limit", stop)
				}
				if eventsEnabled {
					want := []map[string]any{{"provider": "codex", "status": "provider_failed", "phase": "failed", "provider_error_kind": "incomplete_response", "provider_error_reason": "max_messages"}}
					if !reflect.DeepEqual(events, want) {
						t.Fatalf("unsafe or duplicate event: %v", events)
					}
				}
				if scenario != "message-limit-ignore" {
					raw, err := os.ReadFile(bin + ".trace.interrupt")
					if err != nil {
						t.Fatal("missing graceful interruption", err)
					}
					var p codexrpc.TurnInterruptParams
					if json.Unmarshal(raw, &p) != nil || p.ThreadID != FixtureThread || p.TurnID != FixtureTurn {
						t.Fatal("wrong interrupted scope")
					}
				}
			})
		}
	}
}

// The product must resume its native context on an explicit next Run, without
// relaunching the first failed task or recovering into a new thread.
func CodexRPCMessageLimitPreservesSession(t *testing.T, run CodexRun, isLimit func(error) bool) {
	t.Helper()
	for _, scenario := range []string{"message-limit", "message-limit-shutdown-flush"} {
		t.Run(scenario, func(t *testing.T) {
			codexRPCMessageLimitPreservesSession(t, run, isLimit, scenario)
		})
	}
}

func codexRPCMessageLimitPreservesSession(t *testing.T, run CodexRun, isLimit func(error) bool, scenario string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	WriteCodexRPCFixture(t, bin, scenario)
	config := CodexConfig{Bin: bin, Workspace: dir, SessionStore: filepath.Join(dir, "sessions.json"), SessionReuse: true, Timeout: 5 * time.Second}
	if err := run(context.Background(), config, "first task", "conversation"); !isLimit(err) {
		t.Fatal("first Run did not report message limit", err)
	}
	if err := run(context.Background(), config, "explicit follow-up", "conversation"); err != nil {
		t.Fatal("follow-up did not resume", err)
	}
	if scenario == "message-limit-shutdown-flush" {
		raw, err := os.ReadFile(bin + ".trace.tool-effects")
		if err != nil || string(raw) != "completed-tool\n" {
			t.Fatalf("completed tool was replayed or lost: %q %v", raw, err)
		}
	}
	raw, err := os.ReadFile(bin + ".trace.requests")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), " thread/start\n") != 1 || strings.Count(string(raw), " thread/resume\n") != 1 || strings.Count(string(raw), " turn/start\n") != 2 {
		t.Fatal("failed Run was replayed or session lost")
	}
}
