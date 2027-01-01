package agentnode

import (
	"context"
	"errors"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestNodeHandsASuppliedStoreToTheWorkerAndReportsReady(t *testing.T) {
	core := newShutdownTestCore(t)
	node := newShutdownTestNode(t, core, newShutdownTestAdapter(), &shutdownTestLog{})
	store, err := openlinker.OpenFileRuntimeStore(node.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	identity := store.Identity()
	ready := make(chan struct{}, 4)
	node.Store = store
	node.OnReady = func() { ready <- struct{}{} }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- node.Start(ctx) }()
	select {
	case <-ready:
	case err := <-stopped:
		t.Fatalf("the Node stopped before it was ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the ready callback was not called")
	}
	hello := core.snapshot().hello
	if hello.WorkerID != identity.WorkerID || hello.SessionEpoch != identity.SessionEpoch || hello.RuntimeSessionID != identity.RuntimeSessionID {
		t.Fatalf("the Worker opened another session: hello=%#v store=%#v", hello, identity)
	}
	if _, err := openlinker.OpenFileRuntimeStore(node.DataDir); !errors.Is(err, openlinker.ErrDataDirLocked) {
		t.Fatalf("the supplied store does not hold the data directory: %v", err)
	}
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelStop()
	if err := node.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing a store the Worker already closed: %v", err)
	}
	reopened, err := openlinker.OpenFileRuntimeStore(node.DataDir)
	if err != nil {
		t.Fatalf("the Worker did not release the supplied store: %v", err)
	}
	defer reopened.Close()
	if next := reopened.Identity(); next.WorkerID != identity.WorkerID || next.SessionEpoch != identity.SessionEpoch+1 {
		t.Fatalf("identity after the run = %#v, started as %#v", next, identity)
	}
	select {
	case <-ready:
		t.Fatal("the ready callback was called more than once")
	default:
	}
}

func TestNodeWithoutASuppliedStoreLetsTheWorkerOpenTheDataDirectory(t *testing.T) {
	core := newShutdownTestCore(t)
	node := newShutdownTestNode(t, core, newShutdownTestAdapter(), &shutdownTestLog{})
	if node.Store != nil || node.OnReady != nil {
		t.Fatal("a plain Node carries service hooks")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- node.Start(ctx) }()
	eventuallyForTest(t, 10*time.Second, func() bool { return core.snapshot().hello.RuntimeSessionID != "" }, "the plain start")
	if _, err := openlinker.OpenFileRuntimeStore(node.DataDir); !errors.Is(err, openlinker.ErrDataDirLocked) {
		t.Fatalf("the Worker did not open the data directory itself: %v", err)
	}
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelStop()
	if err := node.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	<-stopped
	reopened, err := openlinker.OpenFileRuntimeStore(node.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Identity().WorkerID != core.snapshot().hello.WorkerID {
		t.Fatal("the plain start lost its identity")
	}
}
