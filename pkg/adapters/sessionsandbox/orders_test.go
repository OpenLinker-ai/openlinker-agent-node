//go:build darwin || linux

package sessionsandbox

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

type openedOrder struct {
	session *Session
	err     error
	took    time.Duration
}

func openOrder(ctx context.Context, c Config) openedOrder {
	began := time.Now()
	session, err := OpenClient(ctx, c, "conversation")
	return openedOrder{session: session, err: err, took: time.Since(began)}
}

func openLater(ctx context.Context, c Config) <-chan openedOrder {
	opened := make(chan openedOrder, 1)
	go func() { opened <- openOrder(ctx, c) }()
	return opened
}

func startOrder(t *testing.T, c Config) (*Session, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	order := openOrder(ctx, c)
	if order.err != nil {
		t.Fatal(order.err)
	}
	t.Cleanup(func() { _ = order.session.Close() })
	return order.session, cancel
}

func (order openedOrder) busy() bool {
	return order.err != nil && strings.Contains(order.err.Error(), "native session is busy")
}

func TestAnOrderWaitsUntilACanceledOneHasEnded(t *testing.T) {
	for name, delay := range map[string]time.Duration{"canceled before the next one came": 0, "canceled while the next one waits": lockRetryLimit / 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := configForTest(t)
			ending, cancel := startOrder(t, c)
			if delay == 0 {
				cancel()
			}
			next := openLater(context.Background(), c)
			time.Sleep(delay)
			cancel()
			select {
			case early := <-next:
				t.Fatalf("the next order did not wait for the canceled one: %v", early.err)
			case <-time.After(3 * lockRetryLimit):
			}
			if err := ending.Close(); err != nil {
				t.Fatal(err)
			}
			opened := <-next
			if opened.err != nil {
				t.Fatalf("the next order was refused after the canceled one had ended: %v", opened.err)
			}
			defer opened.session.Close()
			if opened.session.control != ending.control {
				t.Fatal("the next order got another conversation")
			}
		})
	}
}

func TestAnOrderIsRefusedWhileAnotherOneRuns(t *testing.T) {
	c := configForTest(t)
	startOrder(t, c)
	if refused := openOrder(context.Background(), c); !refused.busy() || refused.took > 10*lockRetryLimit {
		t.Fatalf("two orders worked in one conversation, or the second waited too long: %v after %s", refused.err, refused.took)
	}
}

func TestAWaitingOrderIsRefusedOnceAnotherOneRuns(t *testing.T) {
	c := configForTest(t)
	ending, cancel := startOrder(t, c)
	cancel()
	next := openLater(context.Background(), c)
	time.Sleep(2 * lockRetryLimit)
	orders.Store(ending.control, &workingOrder{context.Background()})
	if refused := <-next; !refused.busy() || refused.took > 10*lockRetryLimit {
		t.Fatalf("waited %s for an order that is not ending: %v", refused.took, refused.err)
	}
}

func TestAnOrderDoesNotWaitWithoutEndForACanceledOne(t *testing.T) {
	previous := endingLimit
	t.Cleanup(func() { endingLimit = previous })
	endingLimit = 2 * lockRetryLimit
	c := configForTest(t)
	_, cancel := startOrder(t, c)
	cancel()
	if refused := openOrder(context.Background(), c); !refused.busy() || refused.took < endingLimit || refused.took > 10*endingLimit {
		t.Fatalf("waited %s for an order that never ends: %v", refused.took, refused.err)
	}
}

func TestAWaitingOrderCanBeCanceled(t *testing.T) {
	c := configForTest(t)
	_, cancel := startOrder(t, c)
	cancel()
	ctx, stop := context.WithCancel(context.Background())
	next := openLater(ctx, c)
	time.Sleep(2 * lockRetryLimit)
	stop()
	select {
	case order := <-next:
		if !errors.Is(order.err, context.Canceled) {
			t.Fatalf("the waiting order ended with %v", order.err)
		}
	case <-time.After(lockRetryLimit):
		t.Fatal("the waiting order was canceled and kept waiting")
	}
}

func TestNothingIsRememberedOfAnOrderThatEnded(t *testing.T) {
	for name, end := range map[string]func(*Session) error{"closed": (*Session).Close, "discarded": (*Session).Discard} {
		t.Run(name, func(t *testing.T) {
			session, _ := startOrder(t, configForTest(t))
			if _, known := orders.Load(session.control); !known {
				t.Fatal("nobody can tell that this order is running")
			}
			if err := end(session); err != nil {
				t.Fatal(err)
			}
			if _, known := orders.Load(session.control); known {
				t.Fatal("the order is still remembered")
			}
		})
	}
	t.Run("never started", func(t *testing.T) {
		control := ""
		replaceSweep(t, func(scope providerprocess.SandboxScope) (int, error) {
			control = filepath.Dir(scope.Hidden)
			return 0, providerprocess.ErrSandboxCleanup
		})
		if order := openOrder(context.Background(), configForTest(t)); !errors.Is(order.err, providerprocess.ErrSandboxCleanup) {
			t.Fatalf("the order started: %v", order.err)
		}
		if _, known := orders.Load(control); known {
			t.Fatal("an order that never started is still remembered")
		}
	})
}
