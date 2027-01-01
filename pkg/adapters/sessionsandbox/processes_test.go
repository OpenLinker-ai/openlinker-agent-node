package sessionsandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

func TestOpenClientStopsLeftoversBeforeHandingOutTheSession(t *testing.T) {
	c := configForTest(t)
	previous := terminateSandboxed
	defer func() { terminateSandboxed = previous }()
	var scopes []providerprocess.SandboxScope
	terminateSandboxed = func(_ context.Context, scope providerprocess.SandboxScope) (int, error) {
		scopes = append(scopes, scope)
		return 1, nil
	}
	session, err := OpenClient(context.Background(), c, "leftovers")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if len(scopes) != 1 || scopes[0] != session.ProcessScope() {
		t.Fatalf("session opened without checking for leftovers: %+v", scopes)
	}
	if scopes[0].Writable != session.Workspace() || filepath.Base(scopes[0].Hidden) != "session.lock" || strings.HasPrefix(scopes[0].Hidden, session.data) {
		t.Fatalf("scope cannot tell this session from others: %+v", scopes[0])
	}
	if _, err := os.Stat(scopes[0].Hidden); err != nil {
		t.Fatalf("hidden control file must exist while processes are checked: %v", err)
	}
	if err := session.StopProcesses(); err != nil || len(scopes) != 2 {
		t.Fatalf("explicit stop did not check processes: %v %d", err, len(scopes))
	}
}

func TestOpenClientRefusesASessionWithUnstoppableLeftovers(t *testing.T) {
	c := configForTest(t)
	previous := terminateSandboxed
	defer func() { terminateSandboxed = previous }()
	terminateSandboxed = func(context.Context, providerprocess.SandboxScope) (int, error) {
		return 0, providerprocess.ErrSandboxCleanup
	}
	if session, err := OpenClient(context.Background(), c, "stuck"); !errors.Is(err, providerprocess.ErrSandboxCleanup) {
		if session != nil {
			_ = session.Close()
		}
		t.Fatalf("session with leftover processes was handed out: %v", err)
	}
	terminateSandboxed = func(context.Context, providerprocess.SandboxScope) (int, error) { return 0, nil }
	session, err := OpenClient(context.Background(), c, "stuck")
	if err != nil {
		t.Fatalf("the refused attempt kept the session lock: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStopProcessesIgnoresTheRunContext(t *testing.T) {
	c := configForTest(t)
	previous := terminateSandboxed
	defer func() { terminateSandboxed = previous }()
	terminateSandboxed = func(ctx context.Context, _ providerprocess.SandboxScope) (int, error) { return 0, ctx.Err() }
	ctx, cancel := context.WithCancel(context.Background())
	session, err := OpenClient(ctx, c, "canceled")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	cancel()
	if err := session.StopProcesses(); err != nil {
		t.Fatalf("cancellation must not skip process cleanup: %v", err)
	}
}
