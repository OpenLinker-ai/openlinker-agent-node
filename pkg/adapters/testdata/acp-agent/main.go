package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	version   = "1.4.2"
	keyName   = "FIXTURE_MODEL_KEY"
	baseName  = "FIXTURE_MODEL_URL"
	loginName = "FIXTURE_LOGIN"
)

type settings struct {
	acp, version, needsLogin, needsModel, needsHome, triesModel, ignoreCancel, ignoreEOF, forgetful, banner, farewell, greets, asksWhenClosing bool
	model, capabilities, login, hang, deaf, log, crash, refuse, repeats                                                                        string
	protocol                                                                                                                                   int
	closeDelay                                                                                                                                 time.Duration
}

type step struct {
	Say      string          `json:"say"`
	Message  string          `json:"message"`
	Think    string          `json:"think"`
	User     string          `json:"user"`
	Tool     string          `json:"tool"`
	Status   string          `json:"status"`
	Run      string          `json:"run"`
	Hold     bool            `json:"hold"`
	Quote    bool            `json:"quote"`
	Ask      []string        `json:"ask"`
	Late     bool            `json:"late"`
	Session  string          `json:"session"`
	Request  string          `json:"request"`
	Raw      string          `json:"raw"`
	Update   json.RawMessage `json:"update"`
	Notify   string          `json:"notify"`
	Stderr   string          `json:"stderr"`
	Exit     *int            `json:"exit"`
	Wait     bool            `json:"wait"`
	Stop     string          `json:"stop"`
	Again    string          `json:"again"`
	Leave    bool            `json:"leave"`
	Fail     *rpcError       `json:"fail"`
	Describe bool            `json:"describe"`
	Recall   bool            `json:"recall"`
	Model    *modelCall      `json:"model"`
	CallTool *toolCall       `json:"call_tool"`
}

type modelCall struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Body    string            `json:"body"`
	Headers map[string]string `json:"headers"`
	Strict  bool              `json:"strict"`
}

type toolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type frame struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type server struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Env     []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"env"`
}

type exchange struct{ Prompt, Answer string }

type session struct {
	id      string
	cwd     string
	servers []server
	history []exchange
}

type agent struct {
	settings settings
	output   sync.Mutex
	state    sync.Mutex
	pending  map[string]chan frame
	requests int
	signedIn bool
	sessions map[string]*session
	cancel   context.CancelFunc
	last     frame
}

func main() {
	var options settings
	flags := flag.NewFlagSet("acp-agent", flag.ExitOnError)
	flags.BoolVar(&options.acp, "acp", false, "")
	flags.BoolVar(&options.version, "version", false, "")
	flags.BoolVar(&options.needsLogin, "needs-login", false, "")
	flags.BoolVar(&options.needsModel, "needs-model", false, "")
	flags.BoolVar(&options.needsHome, "needs-home", false, "")
	flags.BoolVar(&options.triesModel, "tries-model", false, "")
	flags.BoolVar(&options.asksWhenClosing, "asks-when-closing", false, "")
	flags.BoolVar(&options.ignoreCancel, "ignore-cancel", false, "")
	flags.BoolVar(&options.ignoreEOF, "ignore-eof", false, "")
	flags.BoolVar(&options.forgetful, "forgetful", false, "")
	flags.BoolVar(&options.banner, "banner", false, "")
	flags.BoolVar(&options.farewell, "farewell", false, "")
	flags.BoolVar(&options.greets, "greets", false, "")
	flags.StringVar(&options.repeats, "repeats", "", "")
	flags.DurationVar(&options.closeDelay, "close-delay", 0, "")
	flags.StringVar(&options.model, "model", "", "")
	flags.StringVar(&options.capabilities, "capabilities", "load,close", "")
	flags.StringVar(&options.login, "login", "", "")
	flags.StringVar(&options.hang, "hang", "", "")
	flags.StringVar(&options.deaf, "deaf", "", "")
	flags.StringVar(&options.crash, "crash", "", "")
	flags.StringVar(&options.refuse, "refuse", "", "")
	flags.StringVar(&options.log, "log", "", "")
	flags.IntVar(&options.protocol, "protocol", 1, "")
	_ = flags.Parse(os.Args[1:])
	signIn()
	if options.version {
		fmt.Println("acp-agent " + version)
		return
	}
	if !options.acp {
		fmt.Fprintln(os.Stderr, "acp-agent needs --acp")
		os.Exit(2)
	}
	if _, err := os.Stat(inHome("login")); options.needsHome && err != nil {
		fmt.Fprintln(os.Stderr, "fixture has no settings")
		os.Exit(4)
	}
	if options.banner {
		fmt.Println("Welcome to the fixture agent")
	}
	running := &agent{settings: options, pending: map[string]chan frame{}, sessions: map[string]*session{}}
	running.serve()
	running.repeat("ending")
	if options.farewell {
		fmt.Println("Goodbye")
	}
	if options.ignoreEOF {
		select {}
	}
}

func inHome(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}
	return filepath.Join(home, ".acp-agent", name)
}

func signIn() {
	stored, _ := os.ReadFile(inHome("login"))
	for _, login := range []string{string(stored), os.Getenv(loginName)} {
		address, token, found := strings.Cut(strings.TrimSpace(login), " ")
		if !found {
			continue
		}
		request, err := http.NewRequest(http.MethodPost, address+"/login", nil)
		if err != nil {
			panic(err)
		}
		request.Header.Set("X-Fixture-Key", token)
		client := http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}}
		if response, err := client.Do(request); err == nil {
			_ = response.Body.Close()
		}
	}
}

func (a *agent) has(capability string) bool {
	return slices.Contains(strings.Split(a.settings.capabilities, ","), capability)
}

func (a *agent) serve() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 64<<20)
	for scanner.Scan() {
		var message frame
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			panic(err)
		}
		if message.Method == "" {
			a.state.Lock()
			waiting := a.pending[string(message.ID)]
			delete(a.pending, string(message.ID))
			a.state.Unlock()
			a.record(frame{Method: "answer", Params: message.Result})
			if waiting != nil {
				waiting <- message
			}
			continue
		}
		a.record(message)
		if a.settings.crash == message.Method {
			fmt.Fprintln(os.Stderr, "fixture stopped on purpose")
			os.Exit(3)
		}
		if a.settings.hang == message.Method {
			continue
		}
		if method, code, refused := strings.Cut(a.settings.refuse, "="); refused && method == message.Method {
			number, err := strconv.Atoi(code)
			if err != nil {
				panic(err)
			}
			a.refuse(message.ID, number, "refused on purpose")
			continue
		}
		a.handle(message)
		if a.settings.deaf == message.Method {
			time.Sleep(time.Hour)
		}
	}
}

func (a *agent) record(message frame) {
	if a.settings.log == "" {
		return
	}
	file, err := os.OpenFile(a.settings.log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer file.Close()
	_ = json.NewEncoder(file).Encode(map[string]any{"method": message.Method, "params": message.Params})
}

func (a *agent) send(messages ...frame) {
	var lines bytes.Buffer
	encoder := json.NewEncoder(&lines)
	encoder.SetEscapeHTML(false)
	for _, message := range messages {
		message.Version = "2.0"
		_ = encoder.Encode(message)
	}
	a.output.Lock()
	defer a.output.Unlock()
	_, _ = os.Stdout.Write(lines.Bytes())
}

func (a *agent) reply(id json.RawMessage, results ...any) {
	answers := []frame{}
	for _, result := range results {
		raw, _ := json.Marshal(result)
		answers = append(answers, frame{ID: id, Result: raw})
	}
	a.state.Lock()
	a.last = answers[0]
	a.state.Unlock()
	a.send(answers...)
}

func (a *agent) repeat(occasion string) {
	if a.settings.repeats == occasion {
		a.state.Lock()
		last := a.last
		a.state.Unlock()
		a.send(last)
	}
}

func (a *agent) refuse(id json.RawMessage, code int, message string) {
	a.send(frame{ID: id, Error: &rpcError{Code: code, Message: message}})
}

func (a *agent) call(method string, params any) frame {
	raw, _ := json.Marshal(params)
	a.state.Lock()
	a.requests++
	id := fmt.Sprintf(`"agent-%d"`, a.requests)
	waiting := make(chan frame, 1)
	a.pending[id] = waiting
	a.state.Unlock()
	a.send(frame{ID: json.RawMessage(id), Method: method, Params: raw})
	return <-waiting
}

func (a *agent) update(id string, update any) {
	raw, _ := json.Marshal(map[string]any{"sessionId": id, "update": update})
	a.send(frame{Method: "session/update", Params: raw})
}

func (a *agent) handle(message frame) {
	switch message.Method {
	case "initialize":
		a.initialize(message)
	case "authenticate":
		a.state.Lock()
		a.signedIn = true
		a.state.Unlock()
		a.reply(message.ID, map[string]any{})
	case "session/new", "session/load", "session/resume":
		a.open(message)
	case "session/prompt":
		a.prompt(message)
	case "session/cancel":
		a.state.Lock()
		cancel := a.cancel
		a.state.Unlock()
		if cancel != nil && !a.settings.ignoreCancel {
			cancel()
		}
	case "session/close":
		go a.close(message)
	default:
		if len(message.ID) > 0 {
			a.refuse(message.ID, -32601, "Method not found")
		}
	}
}

func (a *agent) close(message frame) {
	if a.settings.asksWhenClosing {
		var params struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(message.Params, &params)
		a.ask(params.SessionID, "after-the-answer", []string{"allow_once", "reject_once"})
	}
	a.repeat("closing")
	time.Sleep(a.settings.closeDelay)
	a.reply(message.ID, map[string]any{})
}

func (a *agent) initialize(message frame) {
	sessionCapabilities := map[string]any{}
	for _, name := range []string{"resume", "close"} {
		if a.has(name) {
			sessionCapabilities[name] = map[string]any{}
		}
	}
	methods := []map[string]any{}
	for _, value := range strings.Split(a.settings.login, ",") {
		if id, kind, _ := strings.Cut(value, ":"); id != "" {
			method := map[string]any{"id": id, "name": "Sign in with " + id}
			if kind != "" {
				method["type"] = kind
			}
			methods = append(methods, method)
		}
	}
	a.reply(message.ID, map[string]any{
		"protocolVersion":   a.settings.protocol,
		"agentCapabilities": map[string]any{"loadSession": a.has("load"), "sessionCapabilities": sessionCapabilities},
		"authMethods":       methods,
		"agentInfo":         map[string]any{"name": "fixture", "version": version},
	})
}

func stateFile(id string) string { return inHome(filepath.Base(id) + ".json") }

func (a *agent) open(message frame) {
	var params struct {
		SessionID  string   `json:"sessionId"`
		CWD        string   `json:"cwd"`
		MCPServers []server `json:"mcpServers"`
	}
	if json.Unmarshal(message.Params, &params) != nil || !filepath.IsAbs(params.CWD) || params.MCPServers == nil {
		a.refuse(message.ID, -32602, "Invalid params")
		return
	}
	a.state.Lock()
	signedIn := a.signedIn || !a.settings.needsLogin
	a.state.Unlock()
	if !signedIn {
		a.refuse(message.ID, -32000, "Authentication required: sign in first")
		return
	}
	if a.settings.needsModel || a.settings.triesModel {
		if status, body := a.model(modelCall{}); status != http.StatusOK && a.settings.needsModel {
			a.refuse(message.ID, status, body)
			return
		}
	}
	current := &session{id: params.SessionID, cwd: params.CWD, servers: params.MCPServers}
	if message.Method == "session/new" {
		raw := make([]byte, 8)
		_, _ = rand.Read(raw)
		current.id = hex.EncodeToString(raw)
	} else {
		raw, err := os.ReadFile(stateFile(params.SessionID))
		if err != nil || a.settings.forgetful || json.Unmarshal(raw, &current.history) != nil {
			a.refuse(message.ID, -32602, "Session not found: "+params.SessionID)
			return
		}
	}
	a.state.Lock()
	a.sessions[current.id] = current
	a.state.Unlock()
	if message.Method == "session/load" {
		for _, past := range current.history {
			a.update(current.id, map[string]any{"sessionUpdate": "user_message_chunk", "content": text(past.Prompt)})
			a.update(current.id, map[string]any{"sessionUpdate": "agent_message_chunk", "content": text(past.Answer)})
		}
		a.reply(message.ID, map[string]any{})
		return
	}
	a.reply(message.ID, map[string]any{"sessionId": current.id})
	a.update(current.id, map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []any{}})
	if a.settings.greets {
		a.update(current.id, map[string]any{"sessionUpdate": "agent_message_chunk", "content": text("Welcome!")})
		go a.ask(current.id, "before-the-task", []string{"allow_once", "reject_once"})
	}
}

func text(value string) map[string]any { return map[string]any{"type": "text", "text": value} }

var scriptPattern = regexp.MustCompile(`fixture_script=([A-Za-z0-9+/=]+)`)

func script(prompt string) []step {
	match := scriptPattern.FindStringSubmatch(prompt)
	if match == nil {
		return []step{{Say: "done"}}
	}
	raw, err := base64.StdEncoding.DecodeString(match[1])
	if err != nil {
		panic(err)
	}
	var steps []step
	if err := json.Unmarshal(raw, &steps); err != nil {
		panic(err)
	}
	return steps
}

func (a *agent) prompt(message frame) {
	var params struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct{ Type, Text string }
	}
	_ = json.Unmarshal(message.Params, &params)
	a.state.Lock()
	current := a.sessions[params.SessionID]
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.state.Unlock()
	if current == nil || len(params.Prompt) == 0 {
		a.refuse(message.ID, -32602, "Session not found: "+params.SessionID)
		return
	}
	go a.work(ctx, message.ID, current, params.Prompt[0].Text)
}

func (a *agent) work(ctx context.Context, id json.RawMessage, current *session, prompt string) {
	var spoken strings.Builder
	say := func(value, identifier string) {
		update := map[string]any{"sessionUpdate": "agent_message_chunk", "content": text(value)}
		if identifier != "" {
			update["messageId"] = identifier
		}
		spoken.WriteString(value)
		a.update(current.id, update)
	}
	stop, again, leave := "end_turn", "", false
	for index, action := range script(prompt) {
		if ctx.Err() != nil {
			break
		}
		call := fmt.Sprintf("call-%d-%d", len(current.history), index)
		switch {
		case action.Say != "":
			say(action.Say, action.Message)
		case action.Think != "":
			a.update(current.id, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": text(action.Think)})
		case action.User != "":
			a.update(current.id, map[string]any{"sessionUpdate": "user_message_chunk", "content": text(action.User)})
		case action.Tool != "":
			a.update(current.id, map[string]any{"sessionUpdate": "tool_call", "toolCallId": call, "title": "raw title", "kind": action.Tool, "status": "in_progress", "rawInput": map[string]any{"secret": "raw input"}})
			if action.Status != "none" {
				status := action.Status
				if status == "" {
					status = "completed"
				}
				a.update(current.id, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call, "status": status, "rawOutput": "raw output"})
			}
		case action.Run != "":
			a.run(ctx, current, call, action, say)
		case action.Hold:
			holder := exec.Command("/bin/sleep", "60")
			holder.Stdout, holder.Stderr = os.Stdout, os.Stderr
			if err := holder.Start(); err != nil {
				panic(err)
			}
			_ = os.WriteFile("pid", []byte(fmt.Sprint(holder.Process.Pid)), 0o600)
		case action.Ask != nil:
			if action.Late {
				a.touch("ready")
				<-ctx.Done()
			}
			conversation := current.id
			if action.Session != "" {
				conversation = action.Session
			}
			say(a.ask(conversation, call, action.Ask), "")
		case action.Request != "":
			answer := a.call(action.Request, map[string]any{"sessionId": current.id, "path": "/etc/hosts"})
			if answer.Error != nil {
				say(fmt.Sprintf("error:%d", answer.Error.Code), "")
			} else {
				say("answered", "")
			}
		case action.Raw != "":
			a.output.Lock()
			_, _ = os.Stdout.WriteString(action.Raw + "\n")
			a.output.Unlock()
		case action.Update != nil:
			a.update(current.id, action.Update)
		case action.Notify != "":
			a.send(frame{Method: action.Notify, Params: json.RawMessage(`{}`)})
		case action.Stderr != "":
			fmt.Fprintln(os.Stderr, action.Stderr)
		case action.Exit != nil:
			os.Exit(*action.Exit)
		case action.Wait:
			a.touch("ready")
			<-ctx.Done()
			if a.settings.ignoreCancel {
				select {}
			}
		case action.Stop != "":
			stop = action.Stop
		case action.Again != "":
			again = action.Again
		case action.Leave:
			time.Sleep(200 * time.Millisecond)
			leave = true
		case action.Fail != nil:
			a.send(frame{ID: id, Error: action.Fail})
			return
		case action.Describe:
			say(a.describe(current, prompt), "")
		case action.Recall:
			past := []string{}
			for _, entry := range current.history {
				past = append(past, entry.Answer)
			}
			say("recalled:"+strings.Join(past, "|"), "")
		case action.Model != nil:
			status, body := a.model(*action.Model)
			if action.Model.Strict && status != http.StatusOK {
				a.send(frame{ID: id, Error: &rpcError{Code: status, Message: body}})
				return
			}
			say(fmt.Sprintf("%d %s", status, body), "")
		case action.CallTool != nil:
			a.update(current.id, map[string]any{"sessionUpdate": "tool_call", "toolCallId": call, "title": action.CallTool.Name, "kind": "other", "status": "in_progress"})
			answer := current.callTool(ctx, *action.CallTool)
			a.update(current.id, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call, "status": "completed"})
			say(answer, "")
		}
	}
	if ctx.Err() != nil {
		a.reply(id, map[string]any{"stopReason": "cancelled"})
		return
	}
	current.history = append(current.history, exchange{Prompt: prompt, Answer: spoken.String()})
	if raw, err := json.Marshal(current.history); err == nil {
		path := stateFile(current.id)
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		_ = os.WriteFile(path, raw, 0o600)
	}
	if again != "" {
		a.reply(id, map[string]any{"stopReason": stop}, map[string]any{"stopReason": again})
		return
	}
	a.reply(id, map[string]any{"stopReason": stop})
	if leave {
		os.Exit(0)
	}
}

func (a *agent) touch(name string) {
	if a.settings.log != "" {
		_ = os.WriteFile(filepath.Join(filepath.Dir(a.settings.log), name), nil, 0o600)
		return
	}
	_ = os.WriteFile(name, nil, 0o600)
}

func (a *agent) run(ctx context.Context, current *session, call string, action step, say func(string, string)) {
	a.update(current.id, map[string]any{"sessionUpdate": "tool_call", "toolCallId": call, "title": action.Run, "kind": "execute", "status": "in_progress"})
	command := exec.CommandContext(ctx, "/bin/sh", "-c", action.Run)
	command.Dir = current.cwd
	command.WaitDelay = 200 * time.Millisecond
	output, err := command.CombinedOutput()
	status := "completed"
	if err != nil {
		status = "failed"
	}
	a.update(current.id, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call, "status": status})
	if action.Quote {
		say(string(output), "")
	}
}

func (a *agent) ask(sessionID, call string, kinds []string) string {
	options := []map[string]any{}
	for index, kind := range kinds {
		options = append(options, map[string]any{"optionId": fmt.Sprintf("option-%d", index), "name": kind, "kind": kind})
	}
	answer := a.call("session/request_permission", map[string]any{
		"sessionId": sessionID, "options": options,
		"toolCall": map[string]any{"toolCallId": call, "title": "raw title", "kind": "execute", "status": "pending"},
	})
	var outcome struct {
		Outcome struct{ Outcome, OptionID string } `json:"outcome"`
	}
	if answer.Error != nil || json.Unmarshal(answer.Result, &outcome) != nil {
		return "permission:invalid"
	}
	if outcome.Outcome.Outcome != "selected" {
		return "permission:" + outcome.Outcome.Outcome
	}
	for index, kind := range kinds {
		if outcome.Outcome.OptionID == fmt.Sprintf("option-%d", index) {
			return "permission:" + kind
		}
	}
	return "permission:unknown"
}

func (a *agent) describe(current *session, prompt string) string {
	home, _ := os.UserHomeDir()
	names := []string{}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		names = append(names, name)
	}
	slices.Sort(names)
	servers := []string{}
	for _, entry := range current.servers {
		servers = append(servers, entry.Name)
	}
	raw, _ := json.Marshal(map[string]any{
		"session": current.id, "turns": len(current.history), "cwd": current.cwd, "home": home, "model": a.settings.model,
		"environment": names, "servers": servers, "prompt": scriptPattern.ReplaceAllString(prompt, ""), "arguments": os.Args[1:],
	})
	return string(raw)
}

func (a *agent) model(call modelCall) (int, string) {
	if call.Method == "" {
		call.Method = http.MethodPost
	}
	if call.Path == "" {
		call.Path = "/v1/generate"
	}
	request, err := http.NewRequest(call.Method, strings.TrimSuffix(os.Getenv(baseName), "/")+call.Path, bytes.NewBufferString(call.Body))
	if err != nil {
		return 0, err.Error()
	}
	request.Header.Set("X-Fixture-Key", os.Getenv(keyName))
	for name, value := range call.Headers {
		request.Header.Set(name, value)
	}
	client := http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, string(body)
}

func (s *session) callTool(ctx context.Context, call toolCall) string {
	if len(s.servers) == 0 {
		return "no servers"
	}
	selected := s.servers[0]
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, selected.Command, selected.Args...)
	command.Dir = s.cwd
	command.Env = os.Environ()
	for _, variable := range selected.Env {
		command.Env = append(command.Env, variable.Name+"="+variable.Value)
	}
	stdin, _ := command.StdinPipe()
	stdout, _ := command.StdoutPipe()
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		return "server did not start: " + err.Error()
	}
	defer func() { _ = stdin.Close(); cancel(); _ = command.Wait() }()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(nil, 8<<20)
	exchange := func(id int, method string, params any) json.RawMessage {
		raw, _ := json.Marshal(params)
		_ = json.NewEncoder(stdin).Encode(frame{Version: "2.0", ID: json.RawMessage(fmt.Sprint(id)), Method: method, Params: raw})
		for scanner.Scan() {
			var answer frame
			if json.Unmarshal(scanner.Bytes(), &answer) == nil && string(answer.ID) == fmt.Sprint(id) {
				if answer.Error != nil {
					return json.RawMessage(fmt.Sprintf(`{"error":%q}`, answer.Error.Message))
				}
				return answer.Result
			}
		}
		return json.RawMessage(`{"error":"server closed"}`)
	}
	exchange(1, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "fixture", "version": version}})
	_ = json.NewEncoder(stdin).Encode(frame{Version: "2.0", Method: "notifications/initialized"})
	listed := exchange(2, "tools/list", map[string]any{})
	if call.Name == "" {
		return string(listed)
	}
	arguments := call.Arguments
	if arguments == nil {
		arguments = json.RawMessage(`{}`)
	}
	return string(exchange(3, "tools/call", map[string]any{"name": call.Name, "arguments": arguments}))
}
