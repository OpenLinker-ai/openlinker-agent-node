package agentnode

import (
	"context"
	"time"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const DefaultShutdownTimeout = 10 * time.Second

// processShutdownMargin covers what follows the SDK Worker's shutdown grace:
// its bounded force-cancel wait (2s), the Runtime session close, the store
// close and the local listener stop.
const processShutdownMargin = 5 * time.Second

// ProcessShutdownTimeout bounds a signal-initiated shutdown. It is strictly
// larger than the SDK Worker's own shutdown grace, so a normal Stop finishes
// closing the store and the process exits successfully instead of racing an
// equal outer timer and exiting non-zero first.
const ProcessShutdownTimeout = openlinker.RuntimeWorkerDefaultShutdownTimeout + processShutdownMargin

type JSONMap map[string]any

type RunEvent struct {
	EventType string `json:"event_type"`
	Payload   any    `json:"payload,omitempty"`
}

type AgentError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type RunResult struct {
	Status     string      `json:"status"`
	Output     any         `json:"output,omitempty"`
	Events     []RunEvent  `json:"events,omitempty"`
	Error      *AgentError `json:"error,omitempty"`
	DurationMS int64       `json:"duration_ms,omitempty"`
}

type AdapterResult struct {
	Status string
	Output any
	Events []RunEvent
	Error  *AgentError
}

type HelperInfo struct {
	BaseURL   string            `json:"base_url"`
	Token     string            `json:"token"`
	Headers   map[string]string `json:"headers"`
	Endpoints HelperEndpoints   `json:"endpoints"`
}

type HelperEndpoints struct {
	CallAgent string `json:"call_agent"`
	Events    string `json:"events"`
}

type RunContext struct {
	Batches           agentdelegation.Batches
	Interactions      agentdelegation.Interactions
	MCPSnapshot       any
	PackageSnapshot   any
	AttemptDeadlineAt time.Time
	RunDeadlineAt     time.Time
	Authority         *openlinker.RuntimeAuthorityContext
	ReadDelegatedRun  func(context.Context, string) (*openlinker.RuntimeDelegatedRun, error)
	RunID             string
	AgentID           string
	Input             any
	Metadata          JSONMap
	Source            string
	A2A               JSONMap
	Conversation      *ConversationContext
	Helper            *HelperInfo

	Emit      func(eventType string, payload any)
	CallAgent func(ctx context.Context, targetAgentID string, input any, options CallAgentOptions) (any, error)

	emitChecked func(eventType string, payload any) error
}

type ConversationContext = agentexec.ConversationContext
type ConversationMessage = agentexec.ConversationMessage

type CallAgentOptions struct {
	IdempotencyKey string
	Reason         string
	Metadata       any
}

type Adapter interface {
	Run(ctx context.Context, input any, runCtx RunContext) (any, error)
}
