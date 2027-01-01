package agentnode

import (
	"context"
	"errors"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

var sessionMaintenanceInterval = 6 * time.Hour

type sessionMaintainer interface {
	MaintainSessions(context.Context) (sessionsandbox.MaintenanceReport, error)
}

type leftoverStopper interface {
	StopLeftovers(context.Context) (int, error)
}

func (node *Node) stopLeftovers(ctx context.Context) {
	adapter, ok := node.Adapter.(leftoverStopper)
	if !ok {
		return
	}
	stopped, err := adapter.StopLeftovers(ctx)
	if node.Logger == nil {
		return
	}
	if stopped > 0 {
		node.Logger.Printf("stopped programs that an earlier Node left running in %d sessions", stopped)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		node.Logger.Printf("cannot stop all programs that an earlier Node left running: %v", err)
	}
}

func (node *Node) maintainSessions(ctx context.Context) <-chan struct{} {
	finished := make(chan struct{})
	maintainer, ok := node.Adapter.(sessionMaintainer)
	if !ok {
		close(finished)
		return finished
	}
	go func() {
		defer close(finished)
		unrecorded := 0
		for {
			report, err := maintainer.MaintainSessions(ctx)
			node.logSessionMaintenance(report, unrecorded, err)
			unrecorded = report.Unrecorded
			select {
			case <-ctx.Done():
				return
			case <-time.After(sessionMaintenanceInterval):
			}
		}
	}()
	return finished
}

func (node *Node) logSessionMaintenance(report sessionsandbox.MaintenanceReport, knownUnrecorded int, err error) {
	if node.Logger == nil {
		return
	}
	if report.Removed > 0 {
		node.Logger.Printf("removed %d expired session workspaces", report.Removed)
	}
	if report.Unrecorded > 0 && report.Unrecorded != knownUnrecorded {
		node.Logger.Printf("kept %d stored sessions without a complete retention record, for example from an earlier version; docs/native-session-isolation.md tells how to remove them", report.Unrecorded)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		node.Logger.Printf("session maintenance failed: %v", err)
	}
}
