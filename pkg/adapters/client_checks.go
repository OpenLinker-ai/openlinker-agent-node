package adapters

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"time"
)

type clientFingerprint struct {
	path     string
	size     int64
	modified time.Time
	identity os.FileInfo
	digest   string
}

func (print clientFingerprint) same(other clientFingerprint) bool {
	return print.path == other.path && print.size == other.size && print.modified.Equal(other.modified) && print.digest == other.digest && os.SameFile(print.identity, other.identity)
}

type clientCheck struct {
	client      clientFingerprint
	done        chan struct{}
	limitations []string
	err         error
	canceled    bool
}

type clientChecks struct {
	mu      sync.Mutex
	prints  map[string]clientFingerprint
	running map[string]*clientCheck
}

var (
	checkedClients       = newClientChecks()
	errCheckDoesNotApply = errors.New("the finished check tried another client or was canceled")
)

func newClientChecks() *clientChecks {
	return &clientChecks{prints: map[string]clientFingerprint{}, running: map[string]*clientCheck{}}
}

func (checks *clientChecks) print(key string) (clientFingerprint, bool) {
	checks.mu.Lock()
	defer checks.mu.Unlock()
	print, known := checks.prints[key]
	return print, known
}

func (checks *clientChecks) join(key string, client clientFingerprint) (current *clientCheck, leads bool) {
	checks.mu.Lock()
	defer checks.mu.Unlock()
	if current, running := checks.running[key]; running {
		return current, false
	}
	current = &clientCheck{client: client, done: make(chan struct{})}
	checks.running[key] = current
	return current, true
}

func (checks *clientChecks) run(ctx context.Context, key string, client clientFingerprint, check func(context.Context) ([]string, error)) ([]string, error) {
	current, leads := checks.join(key, client)
	if leads {
		checks.lead(ctx, key, current, check)
		return current.limitations, current.err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-current.done:
		if current.canceled || !current.client.same(client) {
			return nil, errCheckDoesNotApply
		}
		return slices.Clone(current.limitations), current.err
	}
}

func (checks *clientChecks) lead(ctx context.Context, key string, current *clientCheck, check func(context.Context) ([]string, error)) {
	current.err = errors.New("the tool sandbox check ended unexpectedly")
	defer func() {
		checks.mu.Lock()
		defer checks.mu.Unlock()
		if current.err == nil {
			checks.prints[key] = current.client
		}
		current.canceled = current.err != nil && ctx.Err() != nil
		delete(checks.running, key)
		close(current.done)
	}()
	current.limitations, current.err = check(ctx)
}
