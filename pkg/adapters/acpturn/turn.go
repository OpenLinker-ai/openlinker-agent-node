package acpturn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acprpc"
)

const (
	protocolVersion     = 1
	defaultStartTimeout = 2 * time.Minute
	defaultVersion      = "1"
)

type Config struct {
	Prepare       func(context.Context) (Process, error)
	Workspace     string
	SessionID     string
	AuthMethodID  string
	ClientVersion string
	MCPServers    []MCPServer
	ModelAccess   *acpagent.ModelAccess
	Clean         func(string) string
	AllowTools    bool
	StartTimeout  time.Duration
	Prompt        func(resumed bool) string
	Progress      func(kind, phase string)
}

type MCPServer struct {
	Name    string
	Command string
	Args    []string
	Env     map[string]string
}

type Result struct {
	Answer    string
	SessionID string
	Resumed   bool
	Recovered bool
	CanResume bool
}

type fileSystemCapabilities struct {
	Read  bool `json:"readTextFile"`
	Write bool `json:"writeTextFile"`
}

type clientCapabilities struct {
	FileSystem fileSystemCapabilities `json:"fs"`
	Terminal   bool                   `json:"terminal"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

type initializeParams struct {
	ProtocolVersion int                `json:"protocolVersion"`
	Capabilities    clientCapabilities `json:"clientCapabilities"`
	Info            clientInfo         `json:"clientInfo"`
}

type authMethod struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

type wireVariable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type wireServer struct {
	Name    string         `json:"name"`
	Command string         `json:"command"`
	Args    []string       `json:"args"`
	Env     []wireVariable `json:"env"`
}

type sessionParams struct {
	SessionID string       `json:"sessionId,omitempty"`
	Workspace string       `json:"cwd"`
	Servers   []wireServer `json:"mcpServers"`
}

type sessionReference struct {
	SessionID string `json:"sessionId"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type promptParams struct {
	SessionID string      `json:"sessionId"`
	Prompt    []textBlock `json:"prompt"`
}

type capabilities struct{ load, resume, close bool }

type extent int

const (
	introduction extent = iota
	disposableSession
	completeTurn
)

type turn struct {
	config   Config
	extent   extent
	talk     *conversation
	agent    *agentProcess
	supports capabilities
	result   Result
	unheard  bool
}

func Run(ctx context.Context, config Config) (Result, error) {
	if config.Prompt == nil {
		return Result{}, errors.New("an agent turn needs a prompt")
	}
	return execute(ctx, config, completeTurn)
}

func Check(ctx context.Context, config Config) error {
	config.SessionID = ""
	_, err := execute(ctx, config, disposableSession)
	return err
}

func Introduce(ctx context.Context, config Config) error {
	_, err := execute(ctx, config, introduction)
	return err
}

func execute(ctx context.Context, config Config, extent extent) (result Result, resultErr error) {
	if !filepath.IsAbs(config.Workspace) {
		return Result{}, errors.New("an agent turn needs an absolute workspace path")
	}
	if config.Prepare == nil {
		return Result{}, errors.New("an agent turn needs a command")
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	processCtx, stop := context.WithCancel(context.Background())
	defer stop()
	prepared, err := config.Prepare(processCtx)
	if prepared.Cleanup != nil {
		defer func() {
			if cleanupErr := incomplete(prepared.Cleanup()); cleanupErr != nil {
				result.Answer, resultErr = "", errors.Join(resultErr, cleanupErr)
			}
		}()
	}
	if err != nil {
		return Result{}, err
	}
	current := &turn{config: config, extent: extent, talk: newConversation(ctx, config)}
	current.agent, err = startAgent(prepared, stop, current.talk)
	if err != nil {
		return Result{}, err
	}
	err = current.converse(ctx)
	cleanupErr := current.end(ctx)
	if doubt := current.agent.client.Err(); errors.Is(doubt, acprpc.ErrUnexpectedAnswer) && (err == nil || ctx.Err() == nil) {
		err = current.explain(doubt)
	}
	result = current.result
	var failure *Failure
	if errors.As(err, &failure) && failure.Kind == Exited && failure.Detail == "" {
		failure.Detail = lastWords(current.clean(current.agent.stderr.WholeLines()))
	}
	if err = errors.Join(err, cleanupErr); err != nil {
		result.Answer = ""
	}
	return result, err
}

func (t *turn) converse(ctx context.Context) error {
	timeout := t.config.StartTimeout
	if timeout <= 0 {
		timeout = defaultStartTimeout
	}
	setup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	step, err := "finish starting", t.initialize(setup)
	if err == nil && t.extent > introduction {
		err = t.open(setup)
	}
	if err == nil && t.extent == disposableSession {
		step, err = "close its session", t.closeSession(setup)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if setup.Err() != nil {
			t.unheard = true
			return &Failure{Kind: Unresponsive, Detail: fmt.Sprintf("it did not %s within %s", step, timeout)}
		}
		return t.explain(err)
	}
	if t.extent < completeTurn {
		return nil
	}
	return t.prompt(ctx)
}

func (t *turn) end(ctx context.Context) error {
	grace := exitGrace
	if ctx.Err() != nil || t.unheard {
		grace = interruptedExitGrace
	}
	if t.extent == completeTurn && t.result.SessionID != "" && !t.unheard {
		closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeGrace)
		_ = t.closeSession(closing)
		cancel()
	}
	return t.agent.stop(grace)
}

func (t *turn) closeSession(ctx context.Context) error {
	if !t.supports.close {
		return nil
	}
	err := t.agent.client.Call(ctx, "session/close", sessionReference{SessionID: t.result.SessionID}, nil)
	var rejected *acprpc.Error
	if errors.As(err, &rejected) && rejected.Code == codeUnknownSession {
		return nil
	}
	return err
}

func (t *turn) initialize(ctx context.Context) error {
	version := t.config.ClientVersion
	if version == "" {
		version = defaultVersion
	}
	var response struct {
		ProtocolVersion   int             `json:"protocolVersion"`
		AgentCapabilities json.RawMessage `json:"agentCapabilities"`
		AuthMethods       json.RawMessage `json:"authMethods"`
	}
	if err := t.agent.client.Call(ctx, "initialize", initializeParams{
		ProtocolVersion: protocolVersion,
		Info:            clientInfo{Name: "openlinker-agent-node", Title: "OpenLinker Agent Node", Version: version},
	}, &response); err != nil {
		return err
	}
	if response.ProtocolVersion != protocolVersion {
		return violation(fmt.Sprintf("it speaks protocol version %d, but version %d is required", response.ProtocolVersion, protocolVersion))
	}
	t.supports = readCapabilities(response.AgentCapabilities)
	t.result.CanResume = t.supports.load || t.supports.resume
	if t.config.AuthMethodID == "" {
		return nil
	}
	if err := t.findSignIn(response.AuthMethods); err != nil || t.extent == introduction {
		return err
	}
	return t.signIn(ctx)
}

func readCapabilities(raw json.RawMessage) capabilities {
	var declared struct {
		Load    json.RawMessage            `json:"loadSession"`
		Session map[string]json.RawMessage `json:"sessionCapabilities"`
	}
	_ = json.Unmarshal(raw, &declared)
	supports := func(name string) bool { return bytes.HasPrefix(declared.Session[name], []byte("{")) }
	return capabilities{load: string(declared.Load) == "true", resume: supports("resume"), close: supports("close")}
}

func (t *turn) findSignIn(raw json.RawMessage) error {
	var methods []authMethod
	_ = json.Unmarshal(raw, &methods)
	selected := slices.IndexFunc(methods, func(method authMethod) bool { return method.ID == t.config.AuthMethodID })
	if selected < 0 {
		return &Failure{Kind: Authentication, Detail: "it does not offer the configured sign-in method " + t.config.AuthMethodID}
	}
	if kind := methods[selected].Type; kind != "" && kind != "agent" {
		return &Failure{Kind: Authentication, Detail: "the configured sign-in method " + t.config.AuthMethodID + " needs a terminal; sign in on the computer first"}
	}
	return nil
}

func (t *turn) signIn(ctx context.Context) error {
	err := t.agent.client.Call(ctx, "authenticate", map[string]string{"methodId": t.config.AuthMethodID}, nil)
	var failure *Failure
	if errors.As(t.explain(err), &failure) && failure.declined() {
		if failure.Kind == Unavailable {
			failure.Reason = ReasonServiceFailed
		}
		failure.Kind = Authentication
		return failure
	}
	return err
}

func (t *turn) open(ctx context.Context) error {
	params := sessionParams{Workspace: t.config.Workspace, Servers: wireServers(t.config.MCPServers)}
	if t.config.SessionID != "" {
		resumed, err := t.resume(ctx, params)
		if resumed || err != nil {
			return err
		}
		t.result.Recovered = true
	}
	var created sessionReference
	if err := t.agent.client.Call(ctx, "session/new", params, &created); err != nil {
		return err
	}
	if strings.TrimSpace(created.SessionID) == "" || len(created.SessionID) > maxIdentifierBytes {
		return violation("it returned an invalid session identifier")
	}
	t.result.SessionID = created.SessionID
	t.talk.join(created.SessionID)
	return nil
}

func (t *turn) resume(ctx context.Context, params sessionParams) (bool, error) {
	method := "session/load"
	if t.supports.resume {
		method = "session/resume"
	} else if !t.supports.load {
		return false, nil
	}
	params.SessionID = t.config.SessionID
	err := t.agent.client.Call(ctx, method, params, nil)
	if err == nil {
		t.result.SessionID, t.result.Resumed = t.config.SessionID, true
		t.talk.join(t.config.SessionID)
		return true, nil
	}
	var failure *Failure
	if errors.As(t.explain(err), &failure) && failure.declined() {
		return false, nil
	}
	return false, err
}

func wireServers(servers []MCPServer) []wireServer {
	wire := make([]wireServer, 0, len(servers))
	for _, server := range servers {
		entry := wireServer{Name: server.Name, Command: server.Command, Args: append([]string{}, server.Args...), Env: []wireVariable{}}
		for _, name := range slices.Sorted(maps.Keys(server.Env)) {
			entry.Env = append(entry.Env, wireVariable{Name: name, Value: server.Env[name]})
		}
		wire = append(wire, entry)
	}
	return wire
}

func (t *turn) prompt(ctx context.Context) error {
	params := promptParams{SessionID: t.result.SessionID, Prompt: []textBlock{{Type: "text", Text: t.config.Prompt(t.result.Resumed)}}}
	var response struct {
		StopReason string `json:"stopReason"`
	}
	request, err := t.agent.client.Submit(ctx, promptMethod, params)
	if err == nil {
		defer request.Abandon()
		err = request.Wait(ctx, &response)
	}
	answer := t.talk.finish()
	if cause := ctx.Err(); cause != nil {
		if request != nil && errors.Is(err, cause) {
			t.interrupt(ctx, request)
		}
		return cause
	}
	if err != nil {
		return t.explain(err)
	}
	return t.settle(response.StopReason, answer)
}

func (t *turn) interrupt(ctx context.Context, request *acprpc.Submission) {
	waiting, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelGrace)
	defer cancel()
	t.agent.rememberPrograms()
	_ = t.agent.client.Notify(waiting, "session/cancel", sessionReference{SessionID: t.result.SessionID})
	t.unheard = errors.Is(request.Wait(waiting, nil), context.DeadlineExceeded)
}

func (t *turn) settle(reason, answer string) error {
	switch reason {
	case "end_turn":
		if answer == "" {
			return &Failure{Kind: Incomplete, Reason: ReasonEmptyAnswer}
		}
		t.result.Answer = answer
		return nil
	case ReasonOutputLimit, ReasonStepLimit, ReasonRefusal, ReasonCancelled:
		return &Failure{Kind: Incomplete, Reason: reason}
	}
	return t.explain(violation("it ended the turn for an unknown reason"))
}
