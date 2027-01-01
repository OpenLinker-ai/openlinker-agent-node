//go:build darwin || linux

package providerprocess

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

const (
	sandboxSweepLimit = 5 * time.Second
	sandboxSweepPause = 20 * time.Millisecond
	sandboxCleanScans = 2
)

type sandboxSweep struct {
	list       func() ([]runningProcess, error)
	find       func(int) (runningProcess, error)
	owns       func(runningProcess) (bool, error)
	recognizes func(runningProcess) (bool, error)
	unchanged  func() error
	signal     func(int, syscall.Signal) error
	limit      time.Duration
	pause      time.Duration
}

type sweepProgress struct {
	waiting  map[processKey]bool
	signaled map[processKey]bool
}

func newSandboxSweep(scope SandboxScope) (*sandboxSweep, error) {
	membership, err := newSandboxMembership(scope)
	if err != nil {
		return nil, err
	}
	return &sandboxSweep{
		list: runningProcesses, find: findProcess, owns: membership.owns, recognizes: membership.recognizes, unchanged: membership.unchanged,
		signal: sendSignal, limit: sandboxSweepLimit, pause: sandboxSweepPause,
	}, nil
}

func TerminateSandboxed(ctx context.Context, scope SandboxScope) (int, error) {
	sweep, err := newSandboxSweep(scope)
	if err != nil {
		return 0, errors.Join(ErrSandboxCleanup, err)
	}
	return sweep.run(ctx)
}

func SandboxRecognized(scope SandboxScope) (bool, error) {
	sweep, err := newSandboxSweep(scope)
	if err != nil {
		return false, err
	}
	return sweep.recognized()
}

func (sweep *sandboxSweep) recognized() (bool, error) {
	processes, err := sweep.list()
	if err != nil {
		return false, err
	}
	for _, process := range processes {
		if recognized, err := sweep.recognizes(process); err == nil && recognized {
			return true, nil
		}
	}
	return false, nil
}

func (sweep *sandboxSweep) run(ctx context.Context) (int, error) {
	deadline := time.Now().Add(sweep.limit)
	progress := sweepProgress{waiting: map[processKey]bool{}, signaled: map[processKey]bool{}}
	for clean := 0; ; time.Sleep(sweep.pause) {
		if err := sweep.pass(progress); err != nil {
			return len(progress.signaled), errors.Join(ErrSandboxCleanup, err)
		}
		if len(progress.waiting) > 0 {
			clean = 0
		} else if clean++; clean >= sandboxCleanScans {
			return len(progress.signaled), nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return len(progress.signaled), errors.Join(ErrSandboxCleanup, ctx.Err())
		}
	}
}

func (sweep *sandboxSweep) pass(progress sweepProgress) error {
	processes, err := sweep.list()
	if err != nil {
		return err
	}
	for _, process := range processes {
		if process.pid <= 1 || process.pid == os.Getpid() {
			continue
		}
		owned, err := sweep.owns(process)
		if err != nil && sweep.runs(process.key()) {
			return err
		}
		if err == nil && owned {
			progress.waiting[process.key()] = true
		}
	}
	for key := range progress.waiting {
		if err := sweep.unchanged(); err != nil {
			return err
		}
		current, err := sweep.find(key.pid)
		if processEnded(err) || err == nil && current.key() != key {
			delete(progress.waiting, key)
			continue
		}
		if err != nil {
			return err
		}
		if err := sweep.signal(key.pid, syscall.SIGKILL); err != nil && !processEnded(err) {
			return err
		}
		progress.signaled[key] = true
	}
	return sweep.unchanged()
}

func (sweep *sandboxSweep) runs(key processKey) bool {
	current, err := sweep.find(key.pid)
	return err != nil && !processEnded(err) || err == nil && current.key() == key
}
