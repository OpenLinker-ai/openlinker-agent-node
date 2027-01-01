package servicehost

import (
	"context"
	"strings"
	"sync"
)

type fakeRunner struct {
	mu      sync.Mutex
	calls   []string
	results map[string]CommandResult
	errors  map[string]error
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{results: map[string]CommandResult{}, errors: map[string]error{}}
}

func (runner *fakeRunner) run(_ context.Context, name string, args ...string) (CommandResult, error) {
	call := strings.Join(append([]string{name}, args...), " ")
	runner.mu.Lock()
	defer runner.mu.Unlock()
	runner.calls = append(runner.calls, call)
	for prefix, err := range runner.errors {
		if strings.HasPrefix(call, prefix) {
			return CommandResult{}, err
		}
	}
	longest := ""
	for prefix := range runner.results {
		if strings.HasPrefix(call, prefix) && len(prefix) > len(longest) {
			longest = prefix
		}
	}
	return runner.results[longest], nil
}

func (runner *fakeRunner) recorded() []string {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return append([]string(nil), runner.calls...)
}

func (runner *fakeRunner) reset() {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	runner.calls = nil
}
