// Package codexturn runs one Codex app-server turn. It owns protocol ordering,
// bounded output, cancellation and process shutdown, not product tool/session
// policy or the SDK Runtime Worker.
package codexturn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexrpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/provideroutput"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

// ErrSessionMissing only represents the exact missing-rollout protocol errors.
// Callers decide whether to retry a fresh thread and how to persist its identity.
var ErrSessionMissing = errors.New("Codex native session no longer exists")

// ErrProcessCleanup must not be discarded merely because the request context
// was canceled. Cancellation acknowledgement is not process-cleanup evidence.
var ErrProcessCleanup = errors.New("Codex native process cleanup failed")

// ErrResponseMessageLimit is a semantic upstream stop, not a transport outage.
// The active turn is interrupted before returning; callers may retain its
// native session for an explicit follow-up, but must not replay this Run.
var ErrResponseMessageLimit = errors.New("Codex upstream response reached its message limit (max_messages)")

type Observer interface{ ObserveLine([]byte) }

// PreparedCommand is an unstarted, process-tree-owned command. Workspace is the
// path seen by app-server (which may be inside a container). Cleanup runs after
// process shutdown, including failed preparation/start and canceled requests.
// The factory must not assign stdio: Run owns its RPC pipes and bounded stderr.
type PreparedCommand struct {
	Command   *exec.Cmd
	Workspace string
	Cleanup   func()
	// Native factories opt into host-side descendant tracking. Container
	// factories retain their own process namespace and cleanup authority.
	TrackNativeDescendants bool
	Started                func(*os.Process) (func() error, error)
}

type Config struct {
	// Prepare uses a process context deliberately independent from the request:
	// cancellation first sends a scoped turn/interrupt, then kills the tree.
	Prepare                                     func(context.Context) (PreparedCommand, error)
	SessionID, Prompt, Sandbox, Model, Approval string
	Persistent                                  bool
	StartLimit                                  time.Duration
	// LocalImages are host paths sent as localImage inputs after the prompt
	// text in this turn only. Empty keeps the text-only turn unchanged.
	LocalImages []string
	// UseConfiguredPermissions omits the legacy sandbox override on both start
	// and resume. The product must supply an enforced named permission profile.
	UseConfiguredPermissions bool
	// ThreadConfig supplies product overrides, optionally populated by BeforeThread.
	ThreadConfig map[string]json.RawMessage
	// BeforeThread runs after initialized and before thread/start or resume.
	// Any error prevents thread/turn creation and closes the app-server.
	BeforeThread func(context.Context, *codexrpc.Client) error
	Observer     Observer
	Emit         func(string, any) error
	// MessageLimitContinuation, when nonempty, is sent once as a new turn on the
	// same thread and app-server process after the active turn stopped at the
	// upstream message limit and its end was confirmed. The original prompt is
	// never replayed and no thread is started or resumed for it. If the
	// continuation turn also fails, Run still returns ErrResponseMessageLimit.
	// Empty keeps the single-turn behavior. Products choose the text.
	MessageLimitContinuation string
	// OnMessageLimitContinuation runs once, right before the continuation turn
	// is requested. It must not block.
	OnMessageLimitContinuation func()
}

// messageLimitSettle bounds the wait for the stopped turn to end before a
// continuation turn may start on the same thread.
const messageLimitSettle = 2 * time.Second

var trackDescendants = providerprocess.TrackDescendants

func Run(ctx context.Context, config Config) (threadID, final string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if config.Prepare == nil {
		return "", "", errors.New("Codex command factory is required")
	}
	processCtx, stop := context.WithCancel(context.Background())
	defer stop()
	prepared, err := config.Prepare(processCtx)
	if prepared.Cleanup != nil {
		defer prepared.Cleanup()
	}
	if err != nil {
		return "", "", err
	}
	command := prepared.Command
	if command == nil {
		return "", "", errors.New("Codex command factory returned no command")
	}
	workspace, sandbox := prepared.Workspace, config.Sandbox
	sessionID, prompt, persistent := config.SessionID, config.Prompt, config.Persistent
	emit := config.Emit
	stdin, err := command.StdinPipe()
	if err != nil {
		return "", "", err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return "", "", err
	}
	stderr := &provideroutput.Tail{}
	command.Stderr = stderr
	if err := ctx.Err(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return "", "", err
	}
	process, err := providerprocess.Start(command)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return "", "", err
	}
	finishDescendants := func() error { return nil }
	var finishStarted func() error
	giveUp := func(reason error) (string, string, error) {
		stop()
		_ = stdin.Close()
		_ = stdout.Close()
		remains := finishDescendants()
		_ = process.WaitAndEndGroup()
		if remains = errors.Join(remains, providerprocess.StopAfterExit(command.ProcessState, finishStarted)); remains != nil {
			reason = errors.Join(reason, ErrProcessCleanup, remains)
		}
		return "", "", reason
	}
	var refused error
	if prepared.TrackNativeDescendants {
		finish, err := trackDescendants(command.Process)
		if err == nil {
			finishDescendants = finish
		}
		refused = err
	}
	if prepared.Started != nil {
		finish, err := prepared.Started(command.Process)
		finishStarted, refused = finish, errors.Join(refused, err)
	}
	if refused != nil {
		return giveUp(refused)
	}
	client := codexrpc.New(stdin, stdout, func() { stop(); _ = stdin.Close(); _ = stdout.Close() })
	turnID := ""
	turnRequested := false
	// turnSettled records that the current turn already ended or was already
	// interrupted, so shutdown does not wait for a completion that was consumed.
	turnSettled := false
	defer func() {
		interrupted := ctx.Err() != nil || errors.Is(resultErr, ErrResponseMessageLimit)
		if interrupted && turnRequested && !turnSettled {
			interruptCodexRPC(client, threadID, turnID)
		}
		if resultErr == nil || interrupted {
			// EOF requests app-server shutdown and lets native rollout writes
			// finish. Drain StdoutPipe before Wait: Wait closes that pipe and
			// would race the RPC reader's final read with a successful exit.
			// A wedged shutdown still has a bounded process-tree kill.
			// An interrupt acknowledgement does not prove rollout writes or tool
			// teardown finished. A message-limit stop also needs this EOF drain
			// before the product persists its session for an explicit follow-up.
			grace := 2 * time.Second
			if interrupted {
				grace = 500 * time.Millisecond
			}
			_ = stdin.Close()
			select {
			case <-client.Done():
			case <-time.After(grace):
			}
		}
		client.Close()
		if err := finishDescendants(); err != nil {
			resultErr = errors.Join(resultErr, ErrProcessCleanup, err)
		}
		_ = process.WaitAndEndGroup()
		if err := providerprocess.StopAfterExit(command.ProcessState, finishStarted); err != nil {
			resultErr = errors.Join(resultErr, ErrProcessCleanup, err)
		}
		if resultErr == nil {
			if err := client.Err(); err != nil && !errors.Is(err, io.EOF) {
				resultErr = err
			}
		}
	}()
	starting := ctx
	if config.StartLimit > 0 {
		var started context.CancelFunc
		starting, started = context.WithTimeout(ctx, config.StartLimit)
		defer started()
	}
	startFailure := func(err error) error {
		if starting.Err() != nil && ctx.Err() == nil {
			return fmt.Errorf("%w within %s", ErrUnresponsive, config.StartLimit)
		}
		return err
	}
	var initialized codexrpc.InitializeResponse
	if err := client.Call(starting, "initialize", codexrpc.InitializeParams{
		ClientInfo: codexrpc.ClientInfo{Name: "openlinker_worker", Version: "1"},
		Capabilities: &codexrpc.InitializeCapabilities{OptOutNotificationMethods: []string{
			"item/agentMessage/delta", "item/reasoning/summaryTextDelta",
			"item/reasoning/summaryPartAdded", "item/reasoning/textDelta",
			"item/commandExecution/outputDelta",
		}},
	}, &initialized); err != nil {
		return "", "", startFailure(err)
	}
	if err := client.Notify(starting, "initialized", struct{}{}); err != nil {
		return "", "", startFailure(err)
	}
	if config.BeforeThread != nil {
		if err := config.BeforeThread(starting, client); err != nil {
			return "", "", startFailure(err)
		}
	}
	approval := json.RawMessage(`"never"`)
	if config.Approval != "" {
		raw, _ := json.Marshal(config.Approval)
		approval = raw
	}
	mode := codexrpc.SandboxMode(sandbox)
	modeOverride := &mode
	if config.UseConfiguredPermissions {
		modeOverride = nil
	}
	model := strings.TrimSpace(config.Model)
	var modelOverride *string
	if model != "" {
		modelOverride = &model
	}
	if sessionID != "" {
		var resumed codexrpc.ThreadResumeResponse
		err := client.Call(starting, "thread/resume", codexrpc.ThreadResumeParams{Config: config.ThreadConfig, ThreadID: sessionID, Cwd: &workspace, Sandbox: modeOverride, ApprovalPolicy: &approval, Model: modelOverride, ExcludeTurns: boolPtr(true)}, &resumed)
		if err != nil {
			var rpcErr *codexrpc.Error
			if errors.As(err, &rpcErr) && rpcErr.Code == -32600 && (rpcErr.Message == "no rollout found for thread id "+sessionID || rpcErr.Message == "thread not found: "+sessionID) {
				return "", "", ErrSessionMissing
			}
			return "", "", startFailure(err)
		}
		threadID = resumed.Thread.ID
		if threadID != sessionID {
			return "", "", codexrpc.ProtocolError("Codex resumed a different thread")
		}
	} else {
		var started codexrpc.ThreadStartResponse
		if err := client.Call(starting, "thread/start", codexrpc.ThreadStartParams{Config: config.ThreadConfig, Cwd: &workspace, Sandbox: modeOverride, ApprovalPolicy: &approval, Model: modelOverride, Ephemeral: boolPtr(!persistent)}, &started); err != nil {
			return "", "", startFailure(err)
		}
		threadID = started.Thread.ID
	}
	if strings.TrimSpace(threadID) == "" || len(threadID) > 256 {
		return "", "", codexrpc.ProtocolError("Codex returned an invalid thread ID")
	}
	turnRequested = true
	var turn codexrpc.TurnStartResponse
	input := []codexrpc.UserInput{{Type: "text", Text: &prompt}}
	for _, path := range config.LocalImages {
		path := path
		input = append(input, codexrpc.UserInput{Type: "localImage", Path: &path})
	}
	if err := client.Call(ctx, "turn/start", codexrpc.TurnStartParams{ThreadID: threadID, Input: input}, &turn); err != nil {
		return threadID, "", err
	}
	turnID = turn.Turn.ID
	if strings.TrimSpace(turnID) == "" || len(turnID) > 256 {
		return threadID, "", codexrpc.ProtocolError("Codex returned an invalid turn ID")
	}
	observe := config.Observer
	handle := func(event codexrpc.Message) (bool, error) {
		switch event.Method {
		case "item/started", "item/completed":
			// Both item notification shapes share threadId/turnId/item. Decode exact
			// schema fields; arbitrary nested tool output cannot select a session.
			var item codexrpc.ItemCompletedNotification
			if json.Unmarshal(event.Params, &item) != nil {
				return false, codexrpc.ProtocolError("Codex emitted an invalid item event")
			}
			if item.ThreadID != threadID || item.TurnID != turnID {
				return false, nil
			}
			if event.Method == "item/completed" {
				if text := codexRPCFinal(item.Item); text != "" {
					final = text
				}
			}
			var safeSource map[string]any
			raw, _ := json.Marshal(item.Item)
			_ = json.Unmarshal(raw, &safeSource)
			switch safeSource["type"] {
			case "commandExecution":
				safeSource["type"] = "command_execution"
			case "mcpToolCall":
				safeSource["type"] = "mcp_tool_call"
			case "webSearch":
				safeSource["type"] = "web_search"
			}
			raw, _ = json.Marshal(map[string]any{"type": strings.ReplaceAll(event.Method, "/", "."), "item": safeSource})
			if observe != nil {
				observe.ObserveLine(raw)
			}
		case "error":
			var failure codexrpc.ErrorNotification
			if json.Unmarshal(event.Params, &failure) != nil {
				return false, codexrpc.ProtocolError("Codex emitted an invalid error notification")
			}
			if failure.ThreadID != threadID || failure.TurnID != turnID {
				return false, nil
			}
			// The provider supplies this reason; it is not a local item-count
			// heuristic. Never include raw upstream text in results or events.
			const incomplete = "Incomplete response returned, reason: max_messages"
			if strings.HasSuffix(strings.TrimSpace(failure.Error.Message), incomplete) ||
				(failure.Error.AdditionalDetails != nil && strings.HasSuffix(strings.TrimSpace(*failure.Error.AdditionalDetails), incomplete)) {
				final = ""
				return true, ErrResponseMessageLimit
			}
			if failure.WillRetry && emit != nil {
				_ = emit("run.status.changed", map[string]any{"provider": "codex", "status": "provider_retrying", "phase": "retrying"})
			}
		case "turn/completed":
			var completed codexrpc.TurnCompletedNotification
			if json.Unmarshal(event.Params, &completed) != nil {
				return false, codexrpc.ProtocolError("Codex emitted an invalid completed turn")
			}
			if completed.ThreadID != threadID || completed.Turn.ID != turnID {
				return false, nil
			}
			turnSettled = true
			switch completed.Turn.Status {
			case "completed":
				for _, item := range completed.Turn.Items {
					if text := codexRPCFinal(item); text != "" {
						final = text
					}
				}
				if final == "" {
					return true, ErrNoAnswer
				}
				return true, nil
			case "interrupted":
				return true, context.Canceled
			case "failed":
				final = ""
				return true, failedTurn(completed.Turn.Error)
			default:
				final = ""
				return true, codexrpc.ProtocolError("Codex completed with an invalid turn status")
			}
		}
		return false, nil
	}
	wait := func() (string, error) {
		for {
			// Consume already received terminal events before acting on a trailing EOF.
			select {
			case event := <-client.Events():
				done, err := handle(event)
				if done || err != nil {
					return final, err
				}
				continue
			default:
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case event := <-client.Events():
				done, err := handle(event)
				if done || err != nil {
					return final, err
				}
			case <-client.Done():
				select {
				case event := <-client.Events():
					done, err := handle(event)
					if done || err != nil {
						return final, err
					}
				default:
					return "", client.Err()
				}
			}
		}
	}
	messageLimitFailed := func() {
		if emit != nil {
			_ = emit("run.status.changed", map[string]any{
				"provider": "codex", "status": "provider_failed", "phase": "failed",
				"provider_error_kind": "incomplete_response", "provider_error_reason": "max_messages",
			})
		}
	}
	answer, err := wait()
	if !errors.Is(err, ErrResponseMessageLimit) {
		return threadID, answer, err
	}
	continuation := config.MessageLimitContinuation
	if strings.TrimSpace(continuation) == "" || ctx.Err() != nil {
		messageLimitFailed()
		return threadID, "", ErrResponseMessageLimit
	}
	// Only start a second turn once the stopped one has ended: an active turn
	// would otherwise receive the text as steering input or reject the start.
	settled := settleCodexTurn(ctx, client, threadID, turnID)
	// The bounded interrupt was already attempted; repeat it at shutdown only
	// when cancellation may have cut that attempt short.
	turnSettled = settled || ctx.Err() == nil
	if !settled {
		if ctx.Err() != nil {
			return threadID, "", ctx.Err()
		}
		messageLimitFailed()
		return threadID, "", ErrResponseMessageLimit
	}
	if emit != nil {
		_ = emit("run.status.changed", map[string]any{
			"provider": "codex", "status": "provider_continuing", "phase": "continuing",
			"provider_error_kind": "incomplete_response", "provider_error_reason": "max_messages",
		})
	}
	if config.OnMessageLimitContinuation != nil {
		config.OnMessageLimitContinuation()
	}
	final, turnID, turnSettled = "", "", false
	var next codexrpc.TurnStartResponse
	if err := client.Call(ctx, "turn/start", codexrpc.TurnStartParams{ThreadID: threadID, Input: []codexrpc.UserInput{{Type: "text", Text: &continuation}}}, &next); err != nil {
		if ctx.Err() != nil {
			return threadID, "", ctx.Err()
		}
		messageLimitFailed()
		return threadID, "", ErrResponseMessageLimit
	}
	turnID = next.Turn.ID
	if strings.TrimSpace(turnID) == "" || len(turnID) > 256 {
		messageLimitFailed()
		return threadID, "", ErrResponseMessageLimit
	}
	answer, err = wait()
	if err == nil {
		return threadID, answer, nil
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return threadID, "", err
	}
	// Report the original stop; the continuation's own diagnostics may carry
	// raw upstream text and are never returned.
	messageLimitFailed()
	return threadID, "", ErrResponseMessageLimit
}

func boolPtr(value bool) *bool { return &value }
func codexRPCFinal(item codexrpc.ThreadItem) string {
	if item.Type != "agentMessage" || item.Text == nil {
		return ""
	}
	if item.Phase != nil && string(*item.Phase) != "final_answer" {
		return ""
	}
	return strings.TrimSpace(*item.Text)
}

func interruptCodexRPC(client *codexrpc.Client, threadID, turnID string) {
	if threadID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	// turn/started may arrive before the canceled turn/start response. Learn the
	// ID from that scoped notification, then interrupt only that active turn.
	for turnID == "" {
		select {
		case <-ctx.Done():
			return
		case <-client.Done():
			return
		case event := <-client.Events():
			if event.Method == "turn/started" {
				var started codexrpc.TurnStartedNotification
				if json.Unmarshal(event.Params, &started) == nil && started.ThreadID == threadID {
					turnID = started.Turn.ID
				}
			}
		}
	}
	var response codexrpc.TurnInterruptResponse
	if client.Call(ctx, "turn/interrupt", codexrpc.TurnInterruptParams{ThreadID: threadID, TurnID: turnID}, &response) != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-client.Done():
			return
		case event := <-client.Events():
			if event.Method == "turn/completed" {
				var completed codexrpc.TurnCompletedNotification
				if json.Unmarshal(event.Params, &completed) == nil && completed.ThreadID == threadID && completed.Turn.ID == turnID {
					return
				}
			}
		}
	}
}

// settleCodexTurn asks the stopped turn to end and waits for its scoped
// completion. A completion queued before the interrupt also counts. It reports
// false when the end cannot be confirmed within the bound or ctx ends.
func settleCodexTurn(ctx context.Context, client *codexrpc.Client, threadID, turnID string) bool {
	if threadID == "" || turnID == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, messageLimitSettle)
	defer cancel()
	interrupted := make(chan struct{})
	go func() {
		defer close(interrupted)
		var response codexrpc.TurnInterruptResponse
		_ = client.Call(ctx, "turn/interrupt", codexrpc.TurnInterruptParams{ThreadID: threadID, TurnID: turnID}, &response)
	}()
	defer func() { cancel(); <-interrupted }()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-client.Done():
			return false
		case event := <-client.Events():
			if event.Method != "turn/completed" {
				continue
			}
			var completed codexrpc.TurnCompletedNotification
			if json.Unmarshal(event.Params, &completed) == nil && completed.ThreadID == threadID && completed.Turn.ID == turnID {
				return true
			}
		}
	}
}
