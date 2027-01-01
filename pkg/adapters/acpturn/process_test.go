//go:build unix

package acpturn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acprpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
)

func alive(pid int) bool {
	if status, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil && strings.Contains(string(status), ") Z ") {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatalf("%s did not happen", what)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (f *fixture) cancelWhenReady(config Config) (Result, error, time.Duration) {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.t.Context())
	defer cancel()
	var stopped time.Time
	go func() {
		for !exists(filepath.Join(filepath.Dir(f.log), "ready")) && ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		stopped = time.Now()
		cancel()
	}()
	result, err := Run(ctx, config)
	return result, err, time.Since(stopped)
}

func TestCancellationFollowsTheProtocol(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	result, err, elapsed := f.cancelWhenReady(f.config(scripted(action{"say": "partial"}, action{"wait": true})))
	if !errors.Is(err, context.Canceled) || result.Answer != "" {
		t.Fatalf("result %+v, error %v", result, err)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/new", "session/prompt", "session/cancel", "session/close"}) {
		t.Fatalf("calls %v", got)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("a cooperative agent took %s to stop", elapsed)
	}
	f.ended()
}

type expiringOrder struct {
	context.Context
	over chan struct{}
}

func (order expiringOrder) Done() <-chan struct{} { return order.over }

func (order expiringOrder) Err() error {
	select {
	case <-order.over:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestAnOrderThatEndsBeforeTheAgentHasItsTaskIsNotWorkedOn(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(context.Context) (context.Context, context.CancelFunc){
		"canceled": context.WithCancel,
		"out of time": func(parent context.Context) (context.Context, context.CancelFunc) {
			order := expiringOrder{parent, make(chan struct{})}
			return order, sync.OnceFunc(func() { close(order.over) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			first, err := f.run(f.config(scripted(action{"say": "first"})))
			if err != nil {
				t.Fatal(err)
			}
			heard := len(f.methods())
			ctx, end := start(t.Context())
			defer end()
			config := f.config(scripted(action{"say": "unwanted"}))
			config.SessionID = first.SessionID
			task := config.Prompt
			config.Prompt = func(resumed bool) string {
				end()
				return task(resumed)
			}
			if result, err := Run(ctx, config); !errors.Is(err, ctx.Err()) || result.Answer != "" {
				t.Errorf("result %+v, error %v", result, err)
			}
			if got := f.methods()[heard:]; !reflect.DeepEqual(got, []string{"initialize", "session/load", "session/close"}) {
				t.Errorf("calls %v", got)
			}
			f.ended()
			config = f.config(scripted(action{"recall": true}))
			config.SessionID = first.SessionID
			if third, err := f.run(config); err != nil || third.Answer != "recalled:first" {
				t.Errorf("the next turn remembers %q, error %v", third.Answer, err)
			}
		})
	}
}

func TestACancellationNeverOvertakesTheTask(t *testing.T) {
	t.Parallel()
	words := strings.Repeat("word ", 1<<14)
	outcomes := map[string]int{}
	for round := range 300 {
		delay := time.Microsecond << (round % 15)
		ctx, cancel := context.WithCancel(t.Context())
		toAgent, stdin := io.Pipe()
		stdout, fromAgent := io.Pipe()
		config := Config{Prompt: func(bool) string {
			time.AfterFunc(delay, cancel)
			return words
		}}
		talk := newConversation(ctx, config)
		talk.join("session")
		client := acprpc.New(stdin, stdout, talk, func() { _ = stdin.Close(); _ = stdout.Close() })
		heard := make(chan []string, 1)
		go func() {
			methods, lines := []string{}, json.NewDecoder(toAgent)
			for id := json.RawMessage("0"); ; {
				var message struct {
					ID     json.RawMessage
					Method string
				}
				if lines.Decode(&message) != nil {
					heard <- methods
					return
				}
				methods = append(methods, message.Method)
				if message.Method == "session/prompt" {
					id = message.ID
				} else {
					_, _ = io.WriteString(fromAgent, `{"jsonrpc":"2.0","id":`+string(id)+`,"result":{"stopReason":"cancelled"}}`+"\n")
				}
			}
		}()
		current := &turn{config: config, talk: talk, agent: &agentProcess{client: client}, result: Result{SessionID: "session"}}
		if err := current.prompt(ctx); !errors.Is(err, context.Canceled) || current.unheard {
			t.Errorf("error %v, unheard %t", err, current.unheard)
		}
		client.Close()
		got := strings.Join(<-heard, " ")
		outcomes[got]++
		if got != "" && got != "session/prompt session/cancel" || t.Failed() {
			t.Fatalf("canceled after %s: the agent received %q", delay, got)
		}
	}
	if len(outcomes) != 2 {
		t.Fatalf("not every moment of a cancellation was tried: %v", outcomes)
	}
	t.Log(outcomes)
}

type announced struct {
	*conversation
	reached chan struct{}
}

func (talk announced) HandOver(method string, put func() bool) {
	close(talk.reached)
	talk.conversation.HandOver(method, put)
}

func TestATaskIsHeldBackWhenItsOrderEndsWhileTheConversationIsBusy(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(context.Context) (context.Context, context.CancelFunc){
		"canceled": context.WithCancel,
		"out of time": func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(parent, 5*time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 100 {
				ctx, end := start(t.Context())
				toAgent, stdin := io.Pipe()
				stdout, fromAgent := io.Pipe()
				config := Config{Prompt: func(bool) string { return "task" }}
				talk := announced{newConversation(ctx, config), make(chan struct{})}
				talk.join("session")
				client := acprpc.New(stdin, stdout, talk, func() { _ = stdin.Close(); _ = stdout.Close() })
				heard := make(chan string, 1)
				go func() {
					raw, _ := io.ReadAll(toAgent)
					heard <- string(raw)
				}()
				current := &turn{config: config, talk: talk.conversation, agent: &agentProcess{client: client}, result: Result{SessionID: "session"}}
				ended := make(chan error, 1)
				talk.mu.Lock()
				go func() { ended <- current.prompt(ctx) }()
				select {
				case <-talk.reached:
				case <-ctx.Done():
				}
				if name == "canceled" {
					end()
				}
				<-ctx.Done()
				talk.mu.Unlock()
				if err := <-ended; !errors.Is(err, ctx.Err()) || current.unheard {
					t.Errorf("error %v, unheard %t", err, current.unheard)
				}
				end()
				client.Close()
				_ = fromAgent.Close()
				if got := <-heard; got != "" || t.Failed() {
					t.Fatalf("the agent received %q", got)
				}
			}
		})
	}
}

type counted struct {
	*conversation
	answered atomic.Int32
}

func (talk *counted) Request(method string, params json.RawMessage, answer func(any, *acprpc.Error)) {
	talk.conversation.Request(method, params, answer)
	talk.answered.Add(1)
}

func TestATaskIsHeldBackWhenItsOrderEndsWhileTheAgentReadsNothing(t *testing.T) {
	t.Parallel()
	const queued = 128
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	toAgent, stdin := io.Pipe()
	stdout, fromAgent := io.Pipe()
	defer fromAgent.Close()
	config := Config{Prompt: func(bool) string { return "task" }}
	talk := &counted{conversation: newConversation(ctx, config)}
	talk.join("session")
	client := acprpc.New(stdin, stdout, talk, func() { _ = stdin.Close(); _ = stdout.Close() })
	defer client.Close()
	ask := func() {
		t.Helper()
		if _, err := io.WriteString(fromAgent, `{"jsonrpc":"2.0","id":"early","method":"session/request_permission","params":`+permissionQuestion+"}\n"); err != nil {
			t.Fatal(err)
		}
	}
	ask()
	begun := make([]byte, 1)
	if _, err := toAgent.Read(begun); err != nil {
		t.Fatal(err)
	}
	for range queued {
		ask()
	}
	waitFor(t, "answering every request", func() bool { return talk.answered.Load() == queued+1 })
	current := &turn{config: config, talk: talk.conversation, agent: &agentProcess{client: client}, result: Result{SessionID: "session"}}
	ended := make(chan error, 1)
	go func() { ended <- current.prompt(ctx) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) || current.unheard {
			t.Fatalf("error %v, unheard %t", err, current.unheard)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the order still waits for the agent")
	}
	time.AfterFunc(200*time.Millisecond, func() { _ = stdin.Close() })
	lines, heard := json.NewDecoder(io.MultiReader(bytes.NewReader(begun), toAgent)), []string{}
	for {
		var message struct {
			ID     json.RawMessage
			Method string
		}
		if err := lines.Decode(&message); err != nil {
			break
		}
		heard = append(heard, string(message.ID)+message.Method)
	}
	if want := slices.Repeat([]string{`"early"`}, queued+1); !slices.Equal(heard, want) {
		t.Fatalf("the agent received %q", heard)
	}
}

func TestAnAgentThatStopsReadingDoesNotHoldTheOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	started := time.Now()
	if _, err := Run(ctx, f.config(strings.Repeat("long task ", 1<<17), "--deaf", "session/new")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v", err)
	}
	if elapsed, limit := time.Since(started), time.Second+cancelGrace+closeGrace+exitGrace; elapsed > limit {
		t.Fatalf("took %s, limit %s", elapsed, limit)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/new"}) {
		t.Fatalf("calls %v", got)
	}
	f.ended()
}

func TestWhatAnAgentSaysBeforeItsTaskIsIgnored(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config(scripted(action{"say": "done"}), "--greets")
	config.AllowTools = true
	task := config.Prompt
	config.Prompt = func(resumed bool) string {
		waitFor(t, "asking before the task", func() bool { return len(f.outcomes()) == 1 })
		return task(resumed)
	}
	if result, err := f.run(config); err != nil || result.Answer != "done" {
		t.Fatalf("answer %q, error %v", result.Answer, err)
	}
	answers := f.outcomes()
	approved := slices.ContainsFunc(answers, func(answer any) bool {
		outcome, _ := answer.(map[string]any)
		return outcome["outcome"] == "selected"
	})
	if len(answers) != 1 || approved || len(f.progress) != 0 {
		t.Fatalf("permission answers %v, progress %v", answers, f.progress)
	}
}

func TestAnAgentThatIgnoresCancellationIsStopped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, err, elapsed := f.cancelWhenReady(f.config(scripted(action{"wait": true}), "--ignore-cancel", "--ignore-eof"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
	if limit := cancelGrace + closeGrace + exitGrace; elapsed > limit {
		t.Fatalf("took %s, limit %s", elapsed, limit)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"initialize", "session/new", "session/prompt", "session/cancel"}) {
		t.Fatalf("calls %v", got)
	}
	f.ended()
}

func TestACanceledOrderStaysCanceledWhenTheAgentAnswersTwice(t *testing.T) {
	t.Parallel()
	for _, occasion := range []string{"closing", "ending"} {
		t.Run(occasion, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			result, err, _ := f.cancelWhenReady(f.config(scripted(action{"say": "partial"}, action{"wait": true}), "--repeats", occasion))
			if !errors.Is(err, context.Canceled) || errors.Is(err, acprpc.ErrProtocol) || result.Answer != "" {
				t.Fatalf("result %+v, error %v", result, err)
			}
			f.ended()
		})
	}
}

type slowListener struct{}

func (slowListener) Notify(string, json.RawMessage) error {
	time.Sleep(200 * time.Millisecond)
	return nil
}

func (slowListener) Request(string, json.RawMessage, func(any, *acprpc.Error)) {}

func (slowListener) HandOver(_ string, put func() bool) { put() }

func (slowListener) Answered(string) {}

func TestTheLastWordsOfAnAgentAreHeard(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	command := exec.CommandContext(ctx, "/bin/sh", "-c", `read -r end; printf '%s\n' '{"jsonrpc":"2.0","method":"note"}' '{"jsonrpc":"2.0","id":7,"result":{}}'`)
	agent, err := startAgent(Process{Command: command}, stop, slowListener{})
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.stop(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := agent.client.Err(); !errors.Is(err, acprpc.ErrUnexpectedAnswer) {
		t.Fatalf("the answer before the end was not read: %v", err)
	}
}

const permissionQuestion = `{"sessionId":"session","toolCall":{"toolCallId":"1"},"options":[{"optionId":"a","kind":"allow_once","name":"Allow"}]}`

func TestToolsAreApprovedOnlyWhileTheOrderIsWorkedOn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	talk := newConversation(ctx, Config{AllowTools: true})
	talk.join("session")
	expect := func(when, want string) {
		t.Helper()
		answers := []any{}
		talk.Request("session/request_permission", []byte(permissionQuestion), func(answer any, rejected *acprpc.Error) {
			if talk.mu.TryLock() {
				talk.mu.Unlock()
				t.Errorf("%s: the order can be canceled between the decision and its answer", when)
			}
			answers = append(answers, answer, rejected)
		})
		option := ""
		if want == "selected" {
			option = "a"
		}
		if !reflect.DeepEqual(answers, []any{permissionAnswer(want, option), (*acprpc.Error)(nil)}) {
			t.Errorf("%s: answers %v", when, answers)
		}
	}
	handOver := func(method string, accepted bool) {
		t.Helper()
		talk.HandOver(method, func() bool {
			if talk.mu.TryLock() {
				talk.mu.Unlock()
				t.Errorf("%s: the agent can react before the conversation knows of it", method)
			}
			return accepted
		})
	}
	expect("before the task", "cancelled")
	handOver("session/new", true)
	expect("while the session is opened", "cancelled")
	handOver("session/prompt", false)
	expect("after a task that was held back", "cancelled")
	handOver("session/prompt", true)
	expect("during the task", "selected")
	talk.Answered("session/new")
	expect("after another answer", "selected")
	cancel()
	expect("after the cancellation", "cancelled")
	talk = newConversation(t.Context(), Config{AllowTools: true})
	talk.join("session")
	handOver("session/prompt", true)
	talk.Answered("session/prompt")
	expect("after the task", "cancelled")
}

func TestNothingThatFollowsTheAnswerBelongsToTheTurn(t *testing.T) {
	t.Parallel()
	speech := func(text string) string {
		return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"session","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `"}}}}` + "\n"
	}
	question := `{"jsonrpc":"2.0","id":"late","method":"session/request_permission","params":` + permissionQuestion + "}\n"
	for range 50 {
		toAgent, stdin := io.Pipe()
		stdout, fromAgent := io.Pipe()
		config := Config{AllowTools: true, Prompt: func(bool) string { return "task" }, Progress: func(kind, phase string) { t.Errorf("progress %s %s", kind, phase) }}
		talk := newConversation(t.Context(), config)
		talk.join("session")
		client := acprpc.New(stdin, stdout, talk, func() { _ = stdin.Close(); _ = stdout.Close() })
		current := &turn{config: config, talk: talk, agent: &agentProcess{client: client}, result: Result{SessionID: "session"}}
		ended := make(chan error, 1)
		go func() { ended <- current.prompt(t.Context()) }()
		lines := json.NewDecoder(toAgent)
		var task struct{ ID json.RawMessage }
		if err := lines.Decode(&task); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(fromAgent, speech("done")+`{"jsonrpc":"2.0","id":`+string(task.ID)+`,"result":{"stopReason":"end_turn"}}`+"\n"+question+speech(" and more")); err != nil {
			t.Fatal(err)
		}
		var reply struct{ Result permissionResponse }
		if err := lines.Decode(&reply); err != nil || reply.Result != permissionAnswer("cancelled", "") {
			t.Errorf("the request after the answer: %+v, error %v", reply.Result, err)
		}
		if err := <-ended; err != nil || current.result.Answer != "done" {
			t.Errorf("answer %q, error %v", current.result.Answer, err)
		}
		client.Close()
		if t.Failed() {
			return
		}
	}
}

func TestTheAgentHearsOfACancellationAfterTheAnswersThatPrecedeIt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	toAgent, stdin := io.Pipe()
	stdout, fromAgent := io.Pipe()
	defer fromAgent.Close()
	config := Config{AllowTools: true, Prompt: func(bool) string { return "task" }}
	talk := newConversation(ctx, config)
	client := acprpc.New(stdin, stdout, talk, func() { _ = stdin.Close(); _ = stdout.Close() })
	defer client.Close()
	current := &turn{config: config, talk: talk, agent: &agentProcess{client: client}, result: Result{SessionID: "session"}}
	go func() { _ = current.prompt(ctx) }()
	lines, heard := bufio.NewReader(toAgent), make(chan string, 1)
	if task, err := lines.ReadString('\n'); err != nil || !strings.Contains(task, `"session/prompt"`) {
		t.Fatalf("the agent received %q, error %v", task, err)
	}
	go func() {
		line, _ := lines.ReadString('\n')
		heard <- line
	}()
	talk.mu.Lock()
	cancel()
	select {
	case line := <-heard:
		t.Errorf("the agent heard of it while an answer was on its way: %s", line)
	case <-time.After(200 * time.Millisecond):
	}
	talk.mu.Unlock()
	select {
	case line := <-heard:
		if !strings.Contains(line, `"session/cancel"`) {
			t.Fatalf("the agent heard %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the agent never heard of the cancellation")
	}
}

func TestAnAgentThatKeepsRunningAfterItsAnswerIsStopped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	started := time.Now()
	result, err := f.run(f.config(scripted(action{"say": "done"}), "--ignore-eof"))
	if err != nil || result.Answer != "done" {
		t.Fatalf("answer %q, error %v", result.Answer, err)
	}
	if elapsed := time.Since(started); elapsed > exitGrace+20*time.Second {
		t.Fatalf("took %s", elapsed)
	}
	f.ended()
}

func TestAnotherProgramWithTheNumberOfAnAgentIsNeverEnded(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		script    string
		arguments []string
		answered  bool
	}{
		"it answered":             {script: scripted(action{"say": "done"}), answered: true},
		"it exited":               {script: scripted(action{"exit": 4})},
		"it had to be ended":      {script: scripted(action{"say": "done"}), arguments: []string{"--ignore-eof"}, answered: true},
		"it left a program alone": {script: scripted(action{"hold": true}, action{"exit": 4})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config(test.script, test.arguments...)
			prepare, intact := config.Prepare, func() bool { return false }
			config.Prepare = func(ctx context.Context) (Process, error) {
				process, err := prepare(ctx)
				providerprocess.ConfigureTree(process.Command)
				intact = providertest.ReuseClientNumber(t, process.Command)
				return process, err
			}
			if _, err := f.run(config); (err == nil) != test.answered || errors.Is(err, ErrProcessCleanup) {
				t.Fatal(err)
			}
			if !intact() {
				t.Fatal("a program that got the number of the agent was ended in its place")
			}
		})
	}
}

func TestWhatARefusedAgentLeavesInItsGroupEndsBeforeItsNumberIsGivenBack(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused by its owner")
	for _, end := range []string{"exit 0", "kill -KILL $$"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			f, left := newFixture(t), providertest.LeaveProgram(t)
			config := f.config(scripted(action{"say": "done"}))
			config.Prepare = func(context.Context) (Process, error) {
				f.command = exec.CommandContext(context.Background(), "/bin/sh", "-c", left.Script+end)
				providerprocess.Configure(f.command)
				return Process{Command: f.command, Started: func(*os.Process) (func() error, error) {
					left.WaitForClient()
					return nil, refused
				}}, nil
			}
			if _, err := f.run(config); !errors.Is(err, refused) || errors.Is(err, ErrProcessCleanup) {
				t.Fatalf("error %v", err)
			}
			if left.Runs(time.Second) {
				t.Fatal("a program of the agent is still running")
			}
		})
	}
}

func TestAChildHoldingTheOutputDoesNotHangTheTurn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pidFile := filepath.Join(f.workspace, "pid")
	started := time.Now()
	config := f.config(scripted(action{"hold": true}, action{"exit": 4}))
	_, err := f.run(config)
	if got := failure(t, err, Exited); got == nil {
		t.Fatal("no failure")
	}
	if elapsed := time.Since(started); elapsed > 20*time.Second {
		t.Fatalf("took %s", elapsed)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "stopping the child", func() bool { return !alive(pid) })
}

func TestHooksBracketTheProcess(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config(scripted(action{"say": "done"}))
	prepare := config.Prepare
	config.Prepare = func(ctx context.Context) (Process, error) {
		process, err := prepare(ctx)
		process.Started = func(started *os.Process) (func() error, error) {
			if started == nil || !alive(started.Pid) {
				t.Error("the hook did not see a running process")
			}
			f.order = append(f.order, "started")
			return func() error {
				if f.command.ProcessState == nil {
					t.Error("the process was still running")
				}
				f.order = append(f.order, "finished")
				return nil
			}, nil
		}
		return process, err
	}
	if _, err := f.run(config); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.order, []string{"started", "finished", "cleanup"}) {
		t.Fatalf("order %v", f.order)
	}
}

func TestARefusedProcessIsStopped(t *testing.T) {
	t.Parallel()
	refused, remains := errors.New("refused by its owner"), errors.New("processes remain")
	for name, finish := range map[string]func() error{"nothing to finish": nil, "not finished": func() error { return remains }} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			config := f.config(scripted(action{"say": "done"}))
			prepare := config.Prepare
			config.Prepare = func(ctx context.Context) (Process, error) {
				process, err := prepare(ctx)
				process.Started = func(*os.Process) (func() error, error) { return finish, refused }
				return process, err
			}
			if _, err := f.run(config); !errors.Is(err, refused) || errors.Is(err, ErrProcessCleanup) != (finish != nil) || errors.Is(err, remains) != (finish != nil) {
				t.Fatalf("error %v", err)
			}
			f.ended()
			if got := f.methods(); len(got) != 0 {
				t.Fatalf("a refused process received %v", got)
			}
		})
	}
}

func TestAnAgentWhoseProgramsCannotBeTrackedIsEndedAndCleanedUp(t *testing.T) {
	track := trackDescendants
	t.Cleanup(func() { trackDescendants = track })
	untracked, refused, remains := errors.New("programs cannot be tracked"), errors.New("refused by its owner"), errors.New("processes remain")
	trackDescendants = func(*os.Process) (func() error, error) { return nil, untracked }
	for name, test := range map[string]struct{ refused, remains error }{
		"nothing is left":           {},
		"something is left":         {remains: remains},
		"it was refused as well":    {refused: refused},
		"nothing went as it should": {refused: refused, remains: remains},
	} {
		t.Run(name, func(t *testing.T) {
			f, finished := newFixture(t), 0
			config := f.config(scripted(action{"say": "done"}))
			prepare := config.Prepare
			config.Prepare = func(ctx context.Context) (Process, error) {
				process, err := prepare(ctx)
				process.TrackDescendants = true
				process.Started = func(*os.Process) (func() error, error) {
					return func() error {
						finished++
						if f.command.ProcessState == nil {
							t.Error("cleaned up before the agent had ended")
						}
						return test.remains
					}, test.refused
				}
				return process, err
			}
			result, err := f.run(config)
			f.ended()
			if !errors.Is(err, untracked) || result.Answer != "" || finished == 0 || !slices.Equal(f.order, []string{"cleanup"}) {
				t.Errorf("%d finish hooks, order %v, answer %q, error %v", finished, f.order, result.Answer, err)
			}
			if test.refused != nil && !errors.Is(err, test.refused) {
				t.Errorf("the refusal was lost: %v", err)
			}
			if left := test.remains != nil; errors.Is(err, ErrProcessCleanup) != left || errors.Is(err, remains) != left {
				t.Errorf("what is left was reported as %v", err)
			}
		})
	}
}

func TestAnAgentThatCannotBeRecordedOnlyWorksWhereThatIsExpected(t *testing.T) {
	record := recordProcess
	t.Cleanup(func() { recordProcess = record })
	unreadable := errors.New("the process list cannot be read")
	for failure, works := range map[error]bool{providerprocess.ErrProcessEnded: true, providerprocess.ErrSandboxCheckUnavailable: true, unreadable: false} {
		t.Run(failure.Error(), func(t *testing.T) {
			recordProcess = func(int) (providerprocess.ProcessRecord, error) { return providerprocess.ProcessRecord{}, failure }
			f := newFixture(t)
			config := f.config(scripted(action{"say": "done"}))
			prepare := config.Prepare
			config.Prepare = func(ctx context.Context) (Process, error) {
				process, err := prepare(ctx)
				process.TrackDescendants = true
				return process, err
			}
			result, err := f.run(config)
			f.ended()
			if works && (err != nil || result.Answer != "done") || !works && (!errors.Is(err, failure) || result.Answer != "") {
				t.Errorf("answer %q, error %v", result.Answer, err)
			}
		})
	}
}

func TestFailedCleanupIsNeverHidden(t *testing.T) {
	t.Parallel()
	remains := errors.New("processes remain")
	fail := func() error { return remains }
	for place, spoil := range map[string]func(*Process){
		"stopping":  func(process *Process) { process.Started = func(*os.Process) (func() error, error) { return fail, nil } },
		"releasing": func(process *Process) { process.Cleanup = fail },
	} {
		for name, script := range map[string][]action{"success": {{"say": "done"}}, "failure": {{"stop": "refusal"}}} {
			t.Run(place+"/"+name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				config := f.config(scripted(script...))
				prepare := config.Prepare
				config.Prepare = func(ctx context.Context) (Process, error) {
					process, err := prepare(ctx)
					spoil(&process)
					return process, err
				}
				result, err := f.run(config)
				if !errors.Is(err, ErrProcessCleanup) || !errors.Is(err, remains) || result.Answer != "" {
					t.Fatalf("result %+v, error %v", result, err)
				}
			})
		}
	}
}

func TestDescendantsOfAnUnsandboxedAgentAreStopped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config(scripted(action{"run": "(sleep 61 >/dev/null 2>&1 & echo $! > pid)"}, action{"say": "done"}))
	prepare := config.Prepare
	config.Prepare = func(ctx context.Context) (Process, error) {
		process, err := prepare(ctx)
		process.TrackDescendants = true
		return process, err
	}
	if _, err := f.run(config); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(f.workspace, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	waitFor(t, "stopping the background command", func() bool { return !alive(pid) })
}

func TestPreparationFailureStillCleansUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	broken := errors.New("no sandbox")
	config := f.config(scripted())
	config.Prepare = func(context.Context) (Process, error) {
		return Process{Cleanup: f.cleanup}, broken
	}
	if _, err := f.run(config); !errors.Is(err, broken) || !reflect.DeepEqual(f.order, []string{"cleanup"}) {
		t.Fatalf("error %v, order %v", err, f.order)
	}
}

func TestAMissingProgramIsReported(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := f.config(scripted())
	prepare := config.Prepare
	config.Prepare = func(ctx context.Context) (Process, error) {
		process, err := prepare(ctx)
		process.Command.Path = filepath.Join(f.workspace, "missing")
		providerprocess.Configure(process.Command)
		return process, err
	}
	if _, err := f.run(config); err == nil {
		t.Fatal("a missing program started")
	}
	if !reflect.DeepEqual(f.order, []string{"cleanup"}) {
		t.Fatalf("order %v", f.order)
	}
}
