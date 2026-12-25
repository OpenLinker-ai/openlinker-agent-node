package acpturn

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/provideroutput"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

var fixtureAgent string

func TestMain(m *testing.M) {
	directory, err := os.MkdirTemp("", "acpturn-")
	if err != nil {
		panic(err)
	}
	fixtureAgent = os.Getenv("OPENLINKER_TEST_ACP_AGENT_BIN")
	if fixtureAgent == "" {
		fixtureAgent = filepath.Join(directory, "acp-agent")
		buildFixture()
	}
	code := m.Run()
	_ = os.RemoveAll(directory)
	os.Exit(code)
}

func buildFixture() {
	if output, err := exec.Command("go", "build", "-o", fixtureAgent, "../testdata/acp-agent").CombinedOutput(); err != nil {
		panic(string(output))
	}
	if output, err := exec.Command(fixtureAgent, "--acp").CombinedOutput(); err != nil {
		panic(string(output))
	}
}

type action map[string]any

func scripted(actions ...action) string {
	raw, _ := json.Marshal(actions)
	return "Complete the task.\nfixture_script=" + base64.StdEncoding.EncodeToString(raw)
}

type fixture struct {
	t         *testing.T
	home      string
	workspace string
	log       string
	command   *exec.Cmd
	resumed   []bool
	mu        sync.Mutex
	progress  []string
	order     []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, home: filepath.Join(root, "home"), workspace: filepath.Join(root, "workspace"), log: filepath.Join(root, "log")}
	for _, path := range []string{f.home, f.workspace} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fixture) config(prompt string, arguments ...string) Config {
	return Config{
		Workspace: f.workspace, StartTimeout: 10 * time.Second,
		Prompt: func(resumed bool) string {
			f.resumed = append(f.resumed, resumed)
			return prompt
		},
		Progress: func(kind, phase string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.progress = append(f.progress, kind+":"+phase)
		},
		Prepare: func(ctx context.Context) (Process, error) {
			f.command = exec.CommandContext(ctx, fixtureAgent, append([]string{"--acp", "--log", f.log}, arguments...)...)
			providerprocess.Configure(f.command)
			f.command.Dir = f.workspace
			f.command.Env = append(os.Environ(), "HOME="+f.home)
			return Process{Command: f.command, Cleanup: f.cleanup}, nil
		},
	}
}

func (f *fixture) cleanup() error {
	f.order = append(f.order, "cleanup")
	return nil
}

func (f *fixture) run(config Config) (Result, error) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 30*time.Second)
	defer cancel()
	return Run(ctx, config)
}

type received struct {
	Method string
	Params map[string]any
}

func (f *fixture) requests() []received {
	f.t.Helper()
	file, err := os.Open(f.log)
	if err != nil {
		return nil
	}
	defer file.Close()
	var all []received
	scanner := bufio.NewScanner(file)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var entry received
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			f.t.Fatal(err)
		}
		all = append(all, entry)
	}
	return all
}

func (f *fixture) methods() []string {
	names := []string{}
	for _, entry := range f.requests() {
		names = append(names, entry.Method)
	}
	return names
}

func (f *fixture) outcomes() []any {
	outcomes := []any{}
	for _, entry := range f.requests() {
		if entry.Method == "answer" {
			outcomes = append(outcomes, entry.Params["outcome"])
		}
	}
	return outcomes
}

func (f *fixture) ended() {
	f.t.Helper()
	if f.command == nil || f.command.ProcessState == nil {
		f.t.Fatal("the agent process was not waited for")
	}
}

func failure(t *testing.T, err error, kind Kind) *Failure {
	t.Helper()
	var found *Failure
	if !errors.As(err, &found) || found.Kind != kind {
		t.Fatalf("got %v, want %s", err, kind)
	}
	return found
}

func TestATurnReturnsTheAnswerAndClosesTheSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	result, err := f.run(f.config(scripted(action{"say": "The report "}, action{"think": "hidden"}, action{"say": "is ready."})))
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "The report is ready." || result.SessionID == "" || result.Resumed || result.Recovered || !result.CanResume {
		t.Fatalf("result %+v", result)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/new", "session/prompt", "session/close"}) {
		t.Fatalf("calls %v", got)
	}
	setup := f.requests()[0].Params
	if setup["protocolVersion"] != 1.0 || !reflect.DeepEqual(setup["clientCapabilities"], map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false}) {
		t.Fatalf("declared more than it supports: %v", setup)
	}
	if opened := f.requests()[1].Params; opened["cwd"] != f.workspace || !reflect.DeepEqual(opened["mcpServers"], []any{}) {
		t.Fatalf("session parameters %v", opened)
	}
	f.ended()
	if !reflect.DeepEqual(f.resumed, []bool{false}) || !reflect.DeepEqual(f.order, []string{"cleanup"}) {
		t.Fatalf("prompts %v cleanup %v", f.resumed, f.order)
	}
}

func TestOnlyTextAfterTheLastToolCallIsTheAnswer(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		script []action
		want   string
	}{
		"tool":                     {[]action{{"say": "Let me look."}, {"tool": "execute"}, {"say": "Found it."}}, "Found it."},
		"permission request":       {[]action{{"say": "May I?"}, {"ask": []string{"reject_once"}}}, "permission:reject_once"},
		"separate messages":        {[]action{{"say": "One", "message": "a"}, {"say": " more", "message": "a"}, {"say": "Two", "message": "b"}}, "One more\n\nTwo"},
		"repeated user text":       {[]action{{"say": "old answer"}, {"user": "old question"}, {"say": "new answer"}}, "new answer"},
		"late tool update":         {[]action{{"tool": "read"}, {"say": "Kept"}, {"update": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "call-0-0", "status": "completed"}}}, "Kept"},
		"unannounced tool":         {[]action{{"say": "before"}, {"update": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "other", "status": "completed"}}, {"say": "after"}}, "after"},
		"content that is not text": {[]action{{"say": "Text"}, {"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "image", "data": "AA==", "mimeType": "image/png"}}}}, "Text"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			result, err := f.run(f.config(scripted(test.script...)))
			if err != nil || result.Answer != test.want {
				t.Fatalf("answer %q, error %v", result.Answer, err)
			}
		})
	}
}

func TestProgressIsNormalized(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, err := f.run(f.config(scripted(
		action{"tool": "execute"}, action{"tool": "fetch", "status": "failed"}, action{"tool": "search"}, action{"tool": "switch_mode"},
		action{"tool": "invented"}, action{"tool": "read", "status": "none"}, action{"say": "done"},
	)))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"command:started", "command:completed", "web_search:started", "web_search:failed", "tool:started", "tool:completed", "tool:started", "tool:completed", "tool:started", "tool:completed", "tool:started"}
	if !reflect.DeepEqual(f.progress, want) {
		t.Fatalf("progress %v", f.progress)
	}
}

func TestAnEarlierSessionContinues(t *testing.T) {
	t.Parallel()
	for capabilities, method := range map[string]string{"load": "session/load", "load,resume": "session/resume", "resume,close": "session/resume"} {
		t.Run(capabilities, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			first, err := f.run(f.config(scripted(action{"say": "remember blue"}), "--capabilities", capabilities))
			if err != nil {
				t.Fatal(err)
			}
			config := f.config(scripted(action{"recall": true}), "--capabilities", capabilities)
			config.SessionID = first.SessionID
			second, err := f.run(config)
			if err != nil {
				t.Fatal(err)
			}
			if second.Answer != "recalled:remember blue" || second.SessionID != first.SessionID || !second.Resumed || second.Recovered || !second.CanResume {
				t.Fatalf("second turn %+v", second)
			}
			if calls := f.methods(); !slices.Contains(calls, method) || strings.Count(strings.Join(calls, " "), "session/new") != 1 {
				t.Fatalf("calls %v", calls)
			}
			if !reflect.DeepEqual(f.resumed, []bool{false, true}) {
				t.Fatalf("prompts %v", f.resumed)
			}
		})
	}
}

func TestAMissingSessionIsReplacedWithTheFullHistory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config(scripted(action{"say": "fresh"}), "--forgetful")
	config.SessionID = "gone"
	result, err := f.run(config)
	if err != nil || result.Answer != "fresh" || result.SessionID == "gone" || result.Resumed || !result.Recovered {
		t.Fatalf("result %+v, error %v", result, err)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/load", "session/new", "session/prompt", "session/close"}) {
		t.Fatalf("calls %v", got)
	}
	if !reflect.DeepEqual(f.resumed, []bool{false}) {
		t.Fatalf("prompts %v", f.resumed)
	}
}

func TestAConversationIsKeptWhenItsAccountIsRefused(t *testing.T) {
	t.Parallel()
	for status, kind := range map[int]Kind{http.StatusUnauthorized: Authentication, http.StatusPaymentRequired: UsageLimited, http.StatusTooManyRequests: UsageLimited} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "declined", status) }))
			defer service.Close()
			f := newFixture(t)
			config := f.config(scripted(action{"say": "fresh"}), "--needs-model")
			config.SessionID = "saved"
			prepare := config.Prepare
			config.Prepare = func(ctx context.Context) (Process, error) {
				process, err := prepare(ctx)
				process.Command.Env = append(process.Command.Env, "FIXTURE_MODEL_URL="+service.URL)
				return process, err
			}
			result, err := f.run(config)
			failure(t, err, kind)
			if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/load"}) || result.Recovered {
				t.Fatalf("the conversation was given up: %v %+v", got, result)
			}
		})
	}
}

func TestAConversationThatCannotBeLoadedNowStartsAgain(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1) == 1 {
			http.Error(w, "overloaded", http.StatusServiceUnavailable)
		}
	}))
	defer service.Close()
	f := newFixture(t)
	config := f.config(scripted(action{"say": "fresh"}), "--needs-model")
	config.SessionID = "saved"
	prepare := config.Prepare
	config.Prepare = func(ctx context.Context) (Process, error) {
		process, err := prepare(ctx)
		process.Command.Env = append(process.Command.Env, "FIXTURE_MODEL_URL="+service.URL)
		return process, err
	}
	result, err := f.run(config)
	if err != nil || result.Answer != "fresh" || result.Resumed || !result.Recovered {
		t.Fatalf("result %+v, error %v", result, err)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/load", "session/new", "session/prompt", "session/close"}) {
		t.Fatalf("calls %v", got)
	}
}

func TestAnAgentWithoutResumeAlwaysStartsFresh(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config(scripted(action{"say": "fresh"}), "--capabilities", "")
	config.SessionID = "saved"
	result, err := f.run(config)
	if err != nil || result.Resumed || !result.Recovered || result.CanResume {
		t.Fatalf("result %+v, error %v", result, err)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/new", "session/prompt"}) {
		t.Fatalf("calls %v", got)
	}
}

func TestPermissionAnswers(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		allow   bool
		options []string
		want    string
	}{
		"allowed once":         {true, []string{"allow_always", "allow_once", "reject_once"}, "allow_once"},
		"only for good":        {true, []string{"reject_once", "allow_always"}, "cancelled"},
		"nothing to allow":     {true, []string{"reject_once"}, "cancelled"},
		"refused once":         {false, []string{"allow_once", "reject_always", "reject_once"}, "reject_once"},
		"only refuse for good": {false, []string{"allow_once", "reject_always"}, "cancelled"},
		"no way to refuse":     {false, []string{"allow_once", "allow_always"}, "cancelled"},
		"no options at all":    {true, []string{}, "cancelled"},
		"unknown option kinds": {true, []string{"allow_forever"}, "cancelled"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config(scripted(action{"ask": test.options}))
			config.AllowTools = test.allow
			result, err := f.run(config)
			if err != nil || result.Answer != "permission:"+test.want {
				t.Fatalf("answer %q, error %v", result.Answer, err)
			}
		})
	}
}

func TestAnApprovalForAnotherSessionIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config(scripted(action{"ask": []string{"allow_once", "reject_once"}, "session": "someone-else"}))
	config.AllowTools = true
	result, err := f.run(config)
	if err != nil || result.Answer != "permission:invalid" {
		t.Fatalf("answer %q, error %v", result.Answer, err)
	}
	if len(f.progress) != 0 {
		t.Fatalf("progress %v", f.progress)
	}
}

func TestNothingIsApprovedAfterACancellation(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ late, heard bool }{
		"canceled while the request was handled":  {},
		"canceled and heard while it was handled": {heard: true},
		"asked after the cancellation":            {late: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			await := func(reached func() bool) {
				for deadline := time.Now().Add(10 * time.Second); !reached(); time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Error("the agent did not get there")
						return
					}
				}
			}
			config := f.config(scripted(action{"ask": []string{"allow_once", "reject_once"}, "late": test.late}))
			config.AllowTools = true
			config.Progress = func(string, string) {
				if test.late {
					return
				}
				cancel()
				if test.heard {
					await(func() bool { return slices.Contains(f.methods(), "session/cancel") })
				}
			}
			if test.late {
				go func() {
					await(func() bool { _, err := os.Stat(filepath.Join(filepath.Dir(f.log), "ready")); return err == nil })
					cancel()
				}()
			}
			if _, err := Run(ctx, config); !errors.Is(err, context.Canceled) {
				t.Fatalf("a canceled turn: %v", err)
			}
			if answers := f.outcomes(); !reflect.DeepEqual(answers, []any{map[string]any{"outcome": "cancelled"}}) {
				t.Fatalf("permission answers after a cancellation: %v", answers)
			}
		})
	}
}

func TestNothingIsApprovedAfterTheAnswer(t *testing.T) {
	t.Parallel()
	for name, last := range map[string]action{"complete": {"say": "done"}, "failed": {"fail": map[string]any{"code": -32603, "message": "broken"}}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config(scripted(action{"ask": []string{"allow_once"}}, last), "--asks-when-closing")
			config.AllowTools = true
			if result, err := f.run(config); (err == nil) != (name == "complete") || err == nil && !strings.HasSuffix(result.Answer, "done") {
				t.Fatalf("answer %q, error %v", result.Answer, err)
			}
			want := []any{map[string]any{"outcome": "selected", "optionId": "option-0"}, map[string]any{"outcome": "cancelled"}}
			if answers := f.outcomes(); !reflect.DeepEqual(answers, want) {
				t.Fatalf("permission answers: %v", answers)
			}
			if !reflect.DeepEqual(f.progress, []string{"command:started"}) {
				t.Fatalf("progress %v", f.progress)
			}
		})
	}
}

func TestRequestsOutsideTheDeclaredCapabilitiesAreRefused(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"fs/read_text_file", "fs/write_text_file", "terminal/create", "_vendor/feature"} {
		f := newFixture(t)
		result, err := f.run(f.config(scripted(action{"request": method})))
		if err != nil || result.Answer != "error:-32601" {
			t.Fatalf("%s: answer %q, error %v", method, result.Answer, err)
		}
	}
}

func TestUnknownMessagesAreIgnored(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	other, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "someone-else", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "not ours"}}}})
	result, err := f.run(f.config(scripted(
		action{"say": "ours"}, action{"raw": string(other)}, action{"notify": "_vendor/notice"},
		action{"update": map[string]any{"sessionUpdate": "invented_update", "value": 1}}, action{"update": map[string]any{"sessionUpdate": "plan", "entries": []any{}}},
	)))
	if err != nil || result.Answer != "ours" {
		t.Fatalf("answer %q, error %v", result.Answer, err)
	}
}

func TestATurnWithoutACompleteAnswerFails(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		script []action
		kind   Kind
		reason string
	}{
		"answer length":  {[]action{{"say": "partial"}, {"stop": "max_tokens"}}, Incomplete, "max_tokens"},
		"turn count":     {[]action{{"say": "partial"}, {"stop": "max_turn_requests"}}, Incomplete, "max_turn_requests"},
		"refusal":        {[]action{{"say": "I cannot"}, {"stop": "refusal"}}, Incomplete, "refusal"},
		"self-cancelled": {[]action{{"say": "partial"}, {"stop": "cancelled"}}, Incomplete, "cancelled"},
		"no text":        {[]action{{"say": "Let me look."}, {"tool": "read"}}, Incomplete, "empty_answer"},
		"blank text":     {[]action{{"say": " \n"}}, Incomplete, "empty_answer"},
		"unknown reason": {[]action{{"say": "x"}, {"stop": "paused"}}, Protocol, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			result, err := f.run(f.config(scripted(test.script...)))
			if got := failure(t, err, test.kind); got.Reason != test.reason {
				t.Fatalf("reason %q", got.Reason)
			}
			if result.Answer != "" || result.SessionID == "" {
				t.Fatalf("result %+v", result)
			}
			f.ended()
		})
	}
}

func TestSignIn(t *testing.T) {
	t.Parallel()
	t.Run("the agent needs a login", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		_, err := f.run(f.config(scripted(), "--needs-login", "--login", "browser:terminal"))
		if got := failure(t, err, Authentication); !strings.Contains(got.Detail, "sign in first") {
			t.Fatalf("detail %q", got.Detail)
		}
	})
	t.Run("the configured method is used", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		config := f.config(scripted(action{"say": "signed in"}), "--needs-login", "--login", "browser:terminal,api-key")
		config.AuthMethodID = "api-key"
		if result, err := f.run(config); err != nil || result.Answer != "signed in" {
			t.Fatalf("answer %q, error %v", result.Answer, err)
		}
		if got := f.methods(); !reflect.DeepEqual(got[:3], []string{"initialize", "authenticate", "session/new"}) {
			t.Fatalf("calls %v", got)
		}
	})
	for code, reason := range map[string]string{"-32603": "", "400": "", "500": ReasonServiceFailed, "503": ReasonServiceFailed} {
		t.Run("the method fails with "+code, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config(scripted(), "--login", "api-key", "--refuse", "authenticate="+code)
			config.AuthMethodID = "api-key"
			_, err := f.run(config)
			if got := failure(t, err, Authentication); got.Detail != "refused on purpose" || got.Reason != reason {
				t.Fatalf("reason %q, detail %q", got.Reason, got.Detail)
			}
		})
	}
	for _, method := range []string{"browser", "absent"} {
		t.Run("a method that cannot be used: "+method, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config(scripted(), "--login", "browser:terminal,api-key")
			config.AuthMethodID = method
			_, err := f.run(config)
			if got := failure(t, err, Authentication); !strings.Contains(got.Detail, method) {
				t.Fatalf("detail %q", got.Detail)
			}
			if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize"}) {
				t.Fatalf("calls %v", got)
			}
		})
	}
}

func TestErrorsFromTheAgent(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		code    int
		message string
		kind    Kind
		detail  string
	}{
		"login lost":                 {-32000, "Session expired", Authentication, "Session expired"},
		"key refused":                {401, "API key not valid", Authentication, "API key not valid"},
		"key forbidden":              {403, "Permission denied", Authentication, "Permission denied"},
		"key refused in its words":   {400, "API key not valid: " + strings.Repeat("x", 400) + " API_KEY_INVALID", Authentication, "API key not valid"},
		"usage limit":                {429, "Rate limit exceeded. Try again later.", UsageLimited, "Rate limit exceeded. Try again later."},
		"no credit":                  {402, "Payment required", UsageLimited, "Payment required"},
		"no credit in its words":     {-32603, "Your credit balance is too low", UsageLimited, "Your credit balance is too low"},
		"service failed":             {500, "line one\nline two\x1b[31m " + strings.Repeat("x", 4000), Unavailable, "line one line two"},
		"service overloaded":         {529, "Overloaded", Unavailable, "Overloaded"},
		"unknown model":              {404, "line one\nline two\x1b[31m " + strings.Repeat("x", 4000), Rejected, "line one line two"},
		"error of the agent itself":  {-32603, "Internal error", Rejected, "Internal error"},
		"not a status of an answer":  {600, "Internal error", Rejected, "Internal error"},
		"refused by a content check": {400, "The request was blocked", Rejected, "The request was blocked"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config(scripted(action{"say": "partial"}, action{"fail": map[string]any{"code": test.code, "message": test.message}}))
			config.ModelAccess = &acpagent.ModelAccess{AuthErrors: []string{"API_KEY_INVALID"}, UsageErrors: []string{"credit balance"}}
			result, err := f.run(config)
			got := failure(t, err, test.kind)
			if !strings.HasPrefix(got.Detail, test.detail) || len(got.Detail) > 320 || strings.ContainsAny(got.Detail, "\n\x1b") {
				t.Fatalf("detail %q", got.Detail)
			}
			if result.Answer != "" {
				t.Fatalf("a failed turn returned %q", result.Answer)
			}
		})
	}
}

func TestProtocolViolationsEndTheTurn(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		script    []action
		arguments []string
		detail    string
	}{
		"text on standard output": {[]action{{"raw": "progress 50%"}, {"wait": true}}, nil, "standard output"},
		"banner":                  {nil, []string{"--banner"}, "standard output"},
		"other version":           {nil, []string{"--protocol", "2"}, "version 2"},
		"stray response":          {[]action{{"raw": `{"jsonrpc":"2.0","id":99,"result":{}}`}, {"wait": true}}, nil, "not waiting"},
		"broken answer":           {[]action{{"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": "text"}}, {"wait": true}}, nil, "answer"},
		"nameless tool":           {[]action{{"update": map[string]any{"sessionUpdate": "tool_call", "title": "x"}}, {"wait": true}}, nil, "tool"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			_, err := f.run(f.config(scripted(test.script...), test.arguments...))
			if got := failure(t, err, Protocol); !strings.Contains(got.Detail, test.detail) {
				t.Fatalf("detail %q", got.Detail)
			}
			f.ended()
		})
	}
}

func TestAnAgentThatEndsEarlyIsAFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	result, err := f.run(f.config(scripted(action{"say": "partial"}, action{"stderr": "out of memory"}, action{"exit": 3})))
	if got := failure(t, err, Exited); !strings.Contains(got.Detail, "out of memory") {
		t.Fatalf("detail %q", got.Detail)
	}
	if result.Answer != "" {
		t.Fatalf("a partial answer was returned: %q", result.Answer)
	}
	f = newFixture(t)
	if _, err := f.run(f.config(scripted(), "--crash", "session/new")); failure(t, err, Exited) == nil {
		t.Fatal("setup crash")
	}
}

func TestPrivateWordsAreRemovedBeforeAFailureIsShortened(t *testing.T) {
	t.Parallel()
	const private = "private-word-91c4"
	many := strings.TrimSpace(strings.Repeat(private+" ", 60))
	for name, steps := range map[string][]action{
		"declined":              {{"fail": map[string]any{"code": -32603, "message": many}}},
		"ended early":           {{"stderr": many}, {"exit": 3}},
		"ended with many words": {{"stderr": private + "\n[hidden] [hidden]" + strings.Repeat("-", provideroutput.MaxDiagnosticBytes-30)}, {"exit": 3}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config(scripted(steps...))
			config.Clean = func(text string) string {
				return strings.TrimRight(strings.ReplaceAll(text, private, "[hidden]"), "-\n")
			}
			_, err := f.run(config)
			var got *Failure
			if !errors.As(err, &got) || !strings.Contains(got.Detail, "[hidden] [hidden]") || len(got.Detail) > 320 {
				t.Fatalf("%v", err)
			}
			for _, part := range []string{"private", "91c4"} {
				if strings.Contains(got.Detail, part) {
					t.Errorf("the failure contains %q: %s", part, got.Detail)
				}
			}
		})
	}
}

func TestAnUnresponsiveAgentIsStopped(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"initialize", "session/new"} {
		f := newFixture(t)
		config := f.config(scripted(), "--hang", method)
		config.StartTimeout = 300 * time.Millisecond
		started := time.Now()
		_, err := f.run(config)
		if got := failure(t, err, Unresponsive); got.Detail == "" {
			t.Fatal("no explanation")
		}
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("took %s", elapsed)
		}
		f.ended()
	}
}

func TestMCPServersAreStdioServersOfTheSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config(scripted(action{"describe": true}))
	config.MCPServers = []MCPServer{{Name: "tools", Command: "/opt/tools", Env: map[string]string{"B": "2", "A": "1"}}}
	if _, err := f.run(config); err != nil {
		t.Fatal(err)
	}
	want := []any{map[string]any{"name": "tools", "command": "/opt/tools", "args": []any{}, "env": []any{map[string]any{"name": "A", "value": "1"}, map[string]any{"name": "B", "value": "2"}}}}
	if got := f.requests()[1].Params["mcpServers"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("servers %v", got)
	}
}

func TestCheckOpensAndClosesADisposableSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config("")
	config.Prompt = nil
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := Check(ctx, config); err != nil {
		t.Fatal(err)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/new", "session/close"}) {
		t.Fatalf("calls %v", got)
	}
	f.ended()
	if err := Check(ctx, f.config("", "--needs-login")); failure(t, err, Authentication) == nil {
		t.Fatal("a missing login passed the check")
	}
}

func TestCheckNeedsAnAgentThatClosesItsSession(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		arguments []string
		kind      Kind
		detail    string
	}{
		"hangs":                  {[]string{"--hang", "session/close"}, Unresponsive, "close its session within"},
		"crashes":                {[]string{"--crash", "session/close"}, Exited, "fixture stopped on purpose"},
		"refuses":                {[]string{"--refuse", "session/close=-32603"}, Rejected, "refused on purpose"},
		"has closed it already":  {[]string{"--refuse", "session/close=-32002"}, "", ""},
		"answers twice":          {[]string{"--repeats", "closing"}, Protocol, "not waiting"},
		"does not offer closing": {[]string{"--capabilities", "load", "--hang", "session/close"}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config("", test.arguments...)
			if test.kind == Unresponsive {
				config.StartTimeout = 2 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			err := Check(ctx, config)
			if test.kind == "" && err != nil {
				t.Fatal(err)
			}
			if test.kind != "" {
				if got := failure(t, err, test.kind); !strings.Contains(got.Detail, test.detail) {
					t.Fatalf("detail %q", got.Detail)
				}
			}
			if name == "does not offer closing" && slices.Contains(f.methods(), "session/close") {
				t.Fatal("asked for something the agent does not offer")
			}
			f.ended()
		})
	}
}

func TestAnAnswerIsKeptWhenClosingTheSessionFails(t *testing.T) {
	t.Parallel()
	for _, arguments := range [][]string{{"--hang", "session/close"}, {"--crash", "session/close"}, {"--refuse", "session/close=-32603"}, {"--ignore-eof", "--close-delay", "2200ms"}, {"--farewell"}} {
		t.Run(arguments[0], func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if result, err := f.run(f.config(scripted(action{"say": "done"}), arguments...)); err != nil || result.Answer != "done" {
				t.Fatalf("answer %q, error %v", result.Answer, err)
			}
			f.ended()
		})
	}
}

func TestAnAgentThatAnswersTwiceDoesNotDeliver(t *testing.T) {
	t.Parallel()
	answered := []action{{"say": "done"}}
	for name, test := range map[string]struct {
		script    []action
		arguments []string
	}{
		"together with the answer":           {[]action{{"say": "done"}, {"again": "end_turn"}}, nil},
		"with another outcome":               {[]action{{"say": "done"}, {"again": "cancelled"}}, nil},
		"after an unfinished answer":         {[]action{{"say": "half"}, {"stop": "max_tokens"}, {"again": "end_turn"}}, nil},
		"without a way to close the session": {[]action{{"say": "done"}, {"again": "end_turn"}}, []string{"--capabilities", "load"}},
		"while the session is closed":        {answered, []string{"--repeats", "closing"}},
		"while the agent ends":               {answered, []string{"--repeats", "ending"}},
		"as its last words":                  {answered, []string{"--repeats", "ending", "--capabilities", "load"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			result, err := f.run(f.config(scripted(test.script...), test.arguments...))
			if got := failure(t, err, Protocol); !strings.Contains(got.Detail, "not waiting") || result.Answer != "" {
				t.Fatalf("detail %q, answer %q", got.Detail, result.Answer)
			}
			f.ended()
		})
	}
}

func TestAnIntroductionNeitherSignsInNorOpensASession(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		arguments []string
		method    string
		kind      Kind
	}{
		"own login":                {[]string{"--needs-login", "--login", "browser:terminal,api-key"}, "", ""},
		"configured method":        {[]string{"--needs-login", "--login", "browser:terminal,api-key"}, "api-key", ""},
		"unknown method":           {[]string{"--login", "api-key"}, "absent", Authentication},
		"method needs a terminal":  {[]string{"--login", "browser:terminal"}, "browser", Authentication},
		"another protocol version": {[]string{"--protocol", "2"}, "", Protocol},
		"no answer":                {[]string{"--hang", "initialize"}, "", Unresponsive},
		"two answers":              {[]string{"--repeats", "ending"}, "", Protocol},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config("", test.arguments...)
			config.AuthMethodID, config.SessionID = test.method, "saved"
			if test.kind == Unresponsive {
				config.StartTimeout = 300 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			err := Introduce(ctx, config)
			if test.kind == "" && err != nil {
				t.Fatal(err)
			}
			if test.kind != "" {
				failure(t, err, test.kind)
			}
			if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize"}) {
				t.Fatalf("calls %v", got)
			}
			f.ended()
		})
	}
}

func TestInvalidConfigurationStartsNothing(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*Config){
		"relative workspace": func(config *Config) { config.Workspace = "workspace" },
		"no command":         func(config *Config) { config.Prepare = nil },
		"no prompt":          func(config *Config) { config.Prompt = nil },
	} {
		f := newFixture(t)
		config := f.config(scripted())
		change(&config)
		if _, err := f.run(config); err == nil {
			t.Fatalf("%s was accepted", name)
		}
		if f.command != nil {
			t.Fatalf("%s started a process", name)
		}
	}
}

func TestFailuresReadAsSentences(t *testing.T) {
	t.Parallel()
	for _, value := range []*Failure{
		{Kind: Authentication, Detail: "sign in"}, {Kind: UsageLimited}, {Kind: Unresponsive, Detail: "no answer"}, {Kind: Protocol, Detail: "x"},
		{Kind: Incomplete, Reason: "max_tokens"}, {Kind: Incomplete, Reason: "empty_answer"}, {Kind: Exited}, {Kind: Rejected, Detail: "y"}, {Kind: Unavailable, Detail: "z"},
	} {
		if text := value.Error(); text == "" || strings.HasSuffix(text, ": ") || strings.Contains(text, "%!") {
			t.Errorf("%s: %q", value.Kind, text)
		}
	}
	if text := fmt.Sprint(&Failure{Kind: Incomplete, Reason: "max_tokens"}); !strings.Contains(text, "max_tokens") {
		t.Fatalf("no reason in %q", text)
	}
}
