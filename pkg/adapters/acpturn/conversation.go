package acpturn

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acprpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/provideroutput"
)

const (
	promptMethod       = "session/prompt"
	maxIdentifierBytes = 512
	maxToolCalls       = 20000
)

type contentChunk struct {
	Content struct {
		Type *string `json:"type"`
		Text string  `json:"text"`
	} `json:"content"`
	MessageID json.RawMessage `json:"messageId"`
}

type toolUpdate struct {
	ID     string          `json:"toolCallId"`
	Kind   json.RawMessage `json:"kind"`
	Status json.RawMessage `json:"status"`
}

type permissionOption struct {
	ID   string `json:"optionId"`
	Kind string `json:"kind"`
}

type permissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

type permissionResponse struct {
	Outcome permissionOutcome `json:"outcome"`
}

func permissionAnswer(outcome, option string) permissionResponse {
	return permissionResponse{Outcome: permissionOutcome{Outcome: outcome, OptionID: option}}
}

type conversation struct {
	order      context.Context
	allowTools bool
	progress   func(kind, phase string)

	mu        sync.Mutex
	session   string
	prompting bool
	text      strings.Builder
	message   string
	tools     map[string]toolState
}

type toolState struct {
	kind     string
	finished bool
}

func newConversation(order context.Context, config Config) *conversation {
	return &conversation{order: order, allowTools: config.AllowTools, progress: config.Progress, tools: map[string]toolState{}}
}

func (c *conversation) join(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session = session
}

func (c *conversation) finish() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prompting = false
	return strings.TrimSpace(c.text.String())
}

func (c *conversation) HandOver(method string, put func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if put() && method == promptMethod {
		c.prompting = true
	}
}

func (c *conversation) Answered(method string) {
	if method == promptMethod {
		c.finish()
	}
}

func violation(detail string) error { return fmt.Errorf("%w: %s", acprpc.ErrProtocol, detail) }

func (c *conversation) Notify(method string, params json.RawMessage) error {
	if method != "session/update" {
		return nil
	}
	var notification struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	var kind struct {
		Name string `json:"sessionUpdate"`
	}
	if json.Unmarshal(params, &notification) != nil || json.Unmarshal(notification.Update, &kind) != nil || kind.Name == "" {
		return violation("a session update was malformed")
	}
	c.mu.Lock()
	relevant := c.prompting && notification.SessionID == c.session
	c.mu.Unlock()
	if !relevant {
		return nil
	}
	switch kind.Name {
	case "agent_message_chunk":
		return c.speak(notification.Update)
	case "user_message_chunk":
		c.mu.Lock()
		defer c.mu.Unlock()
		c.restart()
	case "tool_call", "tool_call_update":
		return c.useTool(notification.Update)
	}
	return nil
}

func (c *conversation) restart() {
	c.text.Reset()
	c.message = ""
}

func (c *conversation) speak(raw json.RawMessage) error {
	var chunk contentChunk
	if json.Unmarshal(raw, &chunk) != nil || chunk.Content.Type == nil {
		return violation("part of the answer was malformed")
	}
	if *chunk.Content.Type != "text" {
		return nil
	}
	var message string
	_ = json.Unmarshal(chunk.MessageID, &message)
	c.mu.Lock()
	defer c.mu.Unlock()
	if message != "" && c.message != "" && message != c.message && c.text.Len() > 0 {
		c.text.WriteString("\n\n")
	}
	if message != "" {
		c.message = message
	}
	if c.text.Len()+len(chunk.Content.Text) > provideroutput.MaxBytes {
		return violation("the answer exceeded the size limit")
	}
	c.text.WriteString(chunk.Content.Text)
	return nil
}

func (c *conversation) useTool(raw json.RawMessage) error {
	var update toolUpdate
	if json.Unmarshal(raw, &update) != nil || update.ID == "" || len(update.ID) > maxIdentifierBytes {
		return violation("a tool update was malformed")
	}
	var kind, status string
	_ = json.Unmarshal(update.Kind, &kind)
	_ = json.Unmarshal(update.Status, &status)
	c.mu.Lock()
	state, known := c.tools[update.ID]
	if !known && len(c.tools) >= maxToolCalls {
		c.mu.Unlock()
		return violation("it reported too many tool calls")
	}
	phases := []string{}
	if !known {
		c.restart()
		state.kind = toolKind(kind)
		phases = append(phases, "started")
	}
	if !state.finished && (status == "completed" || status == "failed") {
		state.finished = true
		phases = append(phases, status)
	}
	c.tools[update.ID] = state
	c.mu.Unlock()
	if c.progress != nil {
		for _, phase := range phases {
			c.progress(state.kind, phase)
		}
	}
	return nil
}

func toolKind(kind string) string {
	switch kind {
	case "execute":
		return "command"
	case "fetch":
		return "web_search"
	}
	return "tool"
}

func (c *conversation) Request(method string, params json.RawMessage, answer func(any, *acprpc.Error)) {
	if method != "session/request_permission" {
		answer(nil, &acprpc.Error{Code: acprpc.CodeMethodNotFound, Message: "Method not found"})
		return
	}
	var request struct {
		SessionID string             `json:"sessionId"`
		ToolCall  json.RawMessage    `json:"toolCall"`
		Options   []permissionOption `json:"options"`
	}
	c.mu.Lock()
	session, prompting := c.session, c.prompting
	c.mu.Unlock()
	if json.Unmarshal(params, &request) != nil || request.SessionID != session || session == "" || prompting && c.useTool(request.ToolCall) != nil {
		answer(nil, &acprpc.Error{Code: acprpc.CodeInvalidParams, Message: "Invalid params"})
		return
	}
	c.permit(request.Options, answer)
}

func (c *conversation) permit(options []permissionOption, answer func(any, *acprpc.Error)) {
	wanted := "reject_once"
	if c.allowTools {
		wanted = "allow_once"
	}
	index := slices.IndexFunc(options, func(option permissionOption) bool { return option.Kind == wanted && option.ID != "" })
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.prompting || c.order.Err() != nil || index < 0 {
		answer(permissionAnswer("cancelled", ""), nil)
		return
	}
	answer(permissionAnswer("selected", options[index].ID), nil)
}
