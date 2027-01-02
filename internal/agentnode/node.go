package agentnode

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	agentexec "github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/readonly"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

// Node is the process-level Adapter shell around the Go SDK RuntimeWorker.
// Runtime transport, session, recovery, journal, spool, lease, and cancellation
// semantics live exclusively in openlinker-go.
type Node struct {
	OpenLinkerURL string
	RuntimeURL    string
	Transport     string
	NodeID        string
	AgentID       string
	AgentToken    string
	DataDir       string

	MTLSCertFile   string
	MTLSKeyFile    string
	MTLSCAFile     string
	MTLSServerName string

	Capacity          int64
	ClaimWait         time.Duration
	CommandWait       time.Duration
	HeartbeatInterval time.Duration
	RetryMinimum      time.Duration
	RetryMaximum      time.Duration

	Adapter   Adapter
	Helper    *LocalHelperServer
	PublicA2A *PublicA2AServer
	Logger    *log.Logger

	Store   openlinker.RuntimeStore
	OnReady func()

	mu       sync.Mutex
	started  bool
	done     chan struct{}
	worker   *openlinker.RuntimeWorker
	lifetime context.Context
	cancel   context.CancelFunc

	// stopHook observes every Stop call in tests; nil in production.
	stopHook func()
}

func (node *Node) Start(parent context.Context) (retErr error) {
	if parent == nil {
		parent = context.Background()
	}
	if node.Adapter == nil {
		return errors.New("adapter is required")
	}

	node.mu.Lock()
	if node.started {
		node.mu.Unlock()
		return errors.New("agent node is already started")
	}
	node.started = true
	node.done = make(chan struct{})
	node.lifetime, node.cancel = context.WithCancel(parent)
	node.mu.Unlock()

	var maintenance <-chan struct{}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), DefaultShutdownTimeout)
		defer cancel()
		if err := node.stopAdapters(shutdownCtx); retErr == nil && err != nil {
			retErr = err
		}
		if maintenance != nil {
			select {
			case <-maintenance:
			case <-shutdownCtx.Done():
			}
		}
		node.mu.Lock()
		if node.started {
			node.started = false
			close(node.done)
		}
		node.worker = nil
		node.cancel = nil
		node.mu.Unlock()
	}()

	node.logConfigurationReport()
	node.logAdapterConfigurationWarnings()
	node.stopLeftovers(node.lifetime)
	if adapter, ok := node.Adapter.(interface{ Preflight(context.Context) error }); ok {
		if err := adapter.Preflight(node.lifetime); err != nil {
			return err
		}
	}
	node.logIsolationLimitations()
	node.logUncheckedLogin()
	maintenance = node.maintainSessions(node.lifetime)
	worker, err := openlinker.NewRuntimeWorker(openlinker.RuntimeWorkerConfig{
		OptionalFeatures: node.optionalFeatures(),
		PlatformURL:      node.OpenLinkerURL,
		RuntimeURL:       node.RuntimeURL,
		Transport:        openlinker.RuntimeTransportMode(node.Transport),
		NodeID:           node.NodeID,
		NodeVersion:      AgentNodeVersion,
		AgentID:          node.AgentID,
		AgentToken:       node.AgentToken,
		DataDir:          node.DataDir,
		MTLS: openlinker.RuntimeMTLSConfig{
			CertFile:   node.MTLSCertFile,
			KeyFile:    node.MTLSKeyFile,
			CAFile:     node.MTLSCAFile,
			ServerName: node.MTLSServerName,
		},
		Capacity:          node.Capacity,
		ClaimWait:         node.ClaimWait,
		CommandWait:       node.CommandWait,
		HeartbeatInterval: node.HeartbeatInterval,
		RetryMinimum:      node.RetryMinimum,
		RetryMaximum:      node.RetryMaximum,
		Handler:           runtimeAdapterHandler{node: node},
		Logger:            node.Logger,
		Store:             node.Store,
		OnReady:           node.readyCallback(),
	})
	if err != nil {
		return err
	}

	if node.Helper != nil {
		if err := node.Helper.Start(node.lifetime); err != nil {
			return err
		}
	}
	if node.PublicA2A != nil {
		node.PublicA2A.Slug = strings.TrimSpace(node.PublicA2A.Slug)
		if node.PublicA2A.Slug == "" {
			node.PublicA2A.Slug = "agent-node"
		}
		proxy, err := node.newPublicA2AProxy(node.lifetime)
		if err != nil {
			return fmt.Errorf("create public A2A Core proxy: %w", err)
		}
		if err := node.PublicA2A.setProxy(proxy); err != nil {
			proxy.Close()
			return err
		}
		if err := node.PublicA2A.Start(node.lifetime); err != nil {
			return err
		}
	}

	node.mu.Lock()
	node.worker = worker
	node.mu.Unlock()
	return node.explainRefusal(worker.Start(node.lifetime))
}

func (node *Node) optionalFeatures() []string {
	if adapter, ok := node.Adapter.(interface{ RuntimeFeatures() []string }); ok {
		return adapter.RuntimeFeatures()
	}
	return nil
}

func (node *Node) registeredFeatures() []string {
	features := append(openlinker.RuntimeRequiredFeatures(), node.optionalFeatures()...)
	slices.Sort(features)
	return features
}

func (node *Node) explainRefusal(err error) error {
	if err == nil || !registrationMismatch(err.Error()) {
		return err
	}
	return fmt.Errorf("OpenLinker refused this Node because its version or capabilities differ from the ones it registered with. It now reports %s with %s. "+
		"Go back to the earlier version and settings, or follow docs/controlled-upgrade.md: %w", AgentNodeVersion, strings.Join(node.registeredFeatures(), ", "), err)
}

func registrationMismatch(text string) bool {
	return strings.Contains(text, string(openlinker.RuntimeRejectClientUpgradeRequired)) ||
		strings.Contains(text, fmt.Sprintf("websocket: close %d", openlinker.RuntimeWSCloseClientUpgradeRequired))
}

func (node *Node) readyCallback() func(openlinker.RuntimeReadyPayload) {
	if node.OnReady == nil {
		return nil
	}
	return func(openlinker.RuntimeReadyPayload) { node.OnReady() }
}

func (node *Node) newPublicA2AProxy(ctx context.Context) (publicA2AProxy, error) {
	if node.PublicA2A == nil {
		return nil, errors.New("public A2A server is not configured")
	}
	return openlinker.NewRuntimeA2AProxy(ctx, openlinker.RuntimeA2AProxyConfig{
		PlatformURL: node.OpenLinkerURL,
		RuntimeURL:  node.RuntimeURL,
		AgentToken:  node.AgentToken,
		AgentSlug:   node.PublicA2A.Slug,
		DataDir:     node.DataDir,
		NodeID:      node.NodeID,
		AgentID:     node.AgentID,
		NodeVersion: AgentNodeVersion,
		Capacity:    node.Capacity,
		MTLS: openlinker.RuntimeMTLSConfig{
			CertFile:   node.MTLSCertFile,
			KeyFile:    node.MTLSKeyFile,
			CAFile:     node.MTLSCAFile,
			ServerName: node.MTLSServerName,
		},
	})
}

func (node *Node) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if node.stopHook != nil {
		node.stopHook()
	}
	node.mu.Lock()
	if !node.started {
		node.mu.Unlock()
		return nil
	}
	worker := node.worker
	done := node.done
	cancel := node.cancel
	node.mu.Unlock()

	// Cancel the shell lifetime even when the SDK Worker has been constructed
	// but has not yet entered Start. Worker.Stop is intentionally idempotent in
	// that window and cannot replace cancellation of the pending Start call.
	if cancel != nil {
		cancel()
	}
	if worker != nil {
		if err := worker.Stop(ctx); err != nil {
			return err
		}
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (node *Node) stopAdapters(ctx context.Context) error {
	if node.cancel != nil {
		node.cancel()
	}
	var firstErr error
	if node.Helper != nil {
		firstErr = node.Helper.Stop(ctx)
	}
	if node.PublicA2A != nil {
		if err := node.PublicA2A.Stop(ctx); firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type runtimeAdapterHandler struct {
	node *Node
}

func (handler runtimeAdapterHandler) Handle(
	ctx context.Context,
	assignment openlinker.RuntimeContext,
) (result openlinker.RuntimeResult, resultErr error) {
	defer func() {
		if recover() != nil {
			result = openlinker.RuntimeResult{
				Status: "failed",
				Error:  &openlinker.RuntimeHandlerError{Code: "ADAPTER_PANIC", Message: "adapter panicked"},
			}
			resultErr = nil
		}
	}()
	if readonly.Protected(assignment) || assignment.CanDelegateBatch() {
		support := protectedSupport(handler.node.Adapter)
		if support == nil {
			return openlinker.RuntimeResult{}, openlinker.ErrRuntimeFeatureUnavailable
		}
		if readonly.Protected(assignment) {
			return support.Client.Handle(ctx, assignment)
		}
		if !support.Batch {
			return openlinker.RuntimeResult{}, openlinker.ErrRuntimeDelegationUnsupported
		}
	}
	assignmentMetadata := JSONMap(assignment.Metadata)
	adapterMetadata := make(JSONMap, len(assignmentMetadata))
	for key, value := range assignmentMetadata {
		if key != "a2a" && key != "conversation" && key != "_openlinker_skill_packages" && key != "_openlinker_mcp_bindings" && key != "_openlinker_mcp_binding" {
			adapterMetadata[key] = value
		}
	}
	runCtx := RunContext{
		Batches:           agentdelegation.BatchesForAssignment(assignment),
		Interactions:      agentdelegation.ForAssignment(assignment),
		MCPSnapshot:       assignmentMetadata["_openlinker_mcp_bindings"],
		PackageSnapshot:   assignmentMetadata["_openlinker_skill_packages"],
		AttemptDeadlineAt: assignment.AttemptDeadlineAt,
		RunDeadlineAt:     assignment.RunDeadlineAt,
		Authority:         assignment.Authority,
		RunID:             assignment.RunID,
		AgentID:           assignment.AgentID,
		Input:             assignment.Input,
		Metadata:          adapterMetadata,
		Source:            "agent_runtime",
		A2A:               jsonMapFromAny(assignmentMetadata["a2a"]),
		Conversation:      trustedConversationContext(assignmentMetadata["conversation"]),
	}
	if assignment.CanReadDelegatedRuns() {
		runCtx.ReadDelegatedRun = assignment.ReadDelegatedRun
	}
	runCtx.emitChecked = assignment.Emit
	runCtx.Emit = func(eventType string, payload any) {
		if err := assignment.Emit(eventType, payload); err != nil && handler.node.Logger != nil {
			handler.node.Logger.Printf("runtime Event was not persisted: %v", err)
		}
	}
	runCtx.CallAgent = func(
		callCtx context.Context,
		targetAgentID string,
		input any,
		options CallAgentOptions,
	) (any, error) {
		return assignment.CallAgent(callCtx, targetAgentID, input, openlinker.RuntimeCallOptions{
			IdempotencyKey: options.IdempotencyKey,
			Reason:         options.Reason,
			Metadata:       options.Metadata,
		})
	}

	var helperSession *LocalHelperSession
	if handler.node.Helper != nil {
		helperSession = handler.node.Helper.CreateSession(assignment.RunID, &runCtx)
		runCtx.Helper = helperSession.Info
		defer helperSession.Close()
	}

	raw, err := handler.node.Adapter.Run(ctx, assignment.Input, runCtx)
	if err != nil {
		if agentexec.IsCleanupFailure(err) && handler.node.Logger != nil {
			handler.node.Logger.Printf("native process cleanup failed for Run %s: %v", assignment.RunID, err)
		}
		adapterErr := normalizeAgentError(err)
		return openlinker.RuntimeResult{
			Status: "failed",
			Error:  &openlinker.RuntimeHandlerError{Code: adapterErr.Code, Message: adapterErr.Message},
		}, nil
	}
	adapterResult := normalizeAdapterResult(raw)
	events := make([]openlinker.RuntimeEvent, len(adapterResult.Events))
	for index, event := range adapterResult.Events {
		events[index] = openlinker.RuntimeEvent{EventType: event.EventType, Payload: event.Payload}
	}
	var runtimeErr *openlinker.RuntimeHandlerError
	if adapterResult.Error != nil {
		runtimeErr = &openlinker.RuntimeHandlerError{Code: adapterResult.Error.Code, Message: adapterResult.Error.Message}
	}
	return openlinker.RuntimeResult{
		Status: adapterResult.Status,
		Output: adapterResult.Output,
		Events: events,
		Error:  runtimeErr,
	}, nil
}
