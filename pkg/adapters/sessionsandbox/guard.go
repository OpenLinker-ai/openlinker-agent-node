package sessionsandbox

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const (
	guardFailureLimit        = 3
	guardDiskCostFactor      = 10
	fullSessionHeadroom      = 64 << 20
	fullSessionHeadroomShare = 8
)

var errGuardStopped = errors.New("session guard stopped")

type fileIdentity struct {
	device     uint64
	inode      uint64
	born       int64
	handleType int32
	handle     string
}

type diskUsage struct {
	total uint64
	large map[fileIdentity]uint64
}

type guardProbes struct {
	owner func() error
	free  func() (uint64, error)
	load  func() (providerprocess.Usage, error)
	disk  func(context.Context) (diskUsage, error)
}

type guardTiming struct {
	owner time.Duration
	free  time.Duration
	load  time.Duration
	disk  time.Duration
}

type Guard struct {
	limits Limits
	probes guardProbes
	timing guardTiming
	meter  *providerprocess.Meter
	cancel context.CancelCauseFunc
	loops  sync.WaitGroup
}

func (s *Session) newGuard() *Guard {
	guard := &Guard{
		limits: s.config.Limits,
		timing: guardTiming{owner: 250 * time.Millisecond, free: 250 * time.Millisecond, load: 500 * time.Millisecond, disk: 2 * time.Second},
		cancel: func(error) {},
	}
	guard.probes = guardProbes{
		owner: s.confirm,
		free: func() (uint64, error) {
			if err := s.confirm(); err != nil {
				return 0, err
			}
			return smallestFreeSpace(s.data, filepath.Dir(s.temporary.path))
		},
		disk: func(ctx context.Context) (diskUsage, error) {
			if err := s.confirm(); err != nil {
				return diskUsage{}, err
			}
			return measureSession(ctx, unlimitedWhenZero(s.config.Limits.MaxFileBytes), s.directory, s.temporary.root)
		},
		load: func() (providerprocess.Usage, error) {
			if err := s.confirm(); err != nil {
				return providerprocess.Usage{}, err
			}
			if guard.meter == nil {
				meter, err := providerprocess.NewMeter(s.ProcessScope())
				if err != nil {
					return providerprocess.Usage{}, err
				}
				guard.meter = meter
			}
			return guard.meter.Measure()
		},
	}
	return guard
}

func (s *Session) Guard(ctx context.Context) (context.Context, *Guard, error) {
	if err := s.confirm(); err != nil {
		return ctx, nil, err
	}
	guard := s.newGuard()
	guarded, err := guard.start(ctx)
	if err != nil {
		return ctx, nil, err
	}
	return guarded, guard, nil
}

func (guard *Guard) start(parent context.Context) (context.Context, error) {
	ctx, cancel := context.WithCancelCause(parent)
	guard.cancel = cancel
	stop := func(err error) (context.Context, error) {
		guard.Stop()
		return parent, err
	}
	if guard.probes.owner != nil {
		guard.watch(ctx, guard.timing.owner, guard.probes.owner)
	}
	if guard.limits.MinFreeDiskBytes > 0 {
		if err := guard.checkFree(); err != nil {
			return stop(err)
		}
		guard.watch(ctx, guard.timing.free, guard.checkFree)
	}
	if guard.limits.MaxProcesses > 0 || guard.limits.MaxMemoryBytes > 0 {
		if err := guard.checkLoad(); err != nil {
			return stop(err)
		}
		guard.watch(ctx, guard.timing.load, guard.checkLoad)
	}
	if guard.limits.MaxDiskBytes > 0 || guard.limits.MaxFileBytes > 0 {
		existing, err := guard.probes.disk(ctx)
		if err != nil {
			return stop(errors.Join(ErrUsageUnmeasured, err))
		}
		check := guard.storageCheck(existing)
		guard.watch(ctx, guard.timing.disk, func() error { return check(ctx) })
	}
	return ctx, nil
}

func (guard *Guard) Track(process *os.Process) {
	if guard == nil || guard.meter == nil || process == nil {
		return
	}
	guard.meter.Track(process.Pid)
}

func (guard *Guard) Stop() {
	if guard == nil {
		return
	}
	guard.cancel(errGuardStopped)
	guard.loops.Wait()
}

func (guard *Guard) watch(ctx context.Context, interval time.Duration, check func() error) {
	guard.loops.Go(func() {
		failures := 0
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			started := time.Now()
			err := check()
			if ctx.Err() != nil {
				return
			}
			var limit *LimitError
			if errors.As(err, &limit) {
				guard.cancel(limit)
				return
			}
			if err == nil {
				failures = 0
			} else if failures++; failures >= guardFailureLimit {
				guard.cancel(errors.Join(ErrUsageUnmeasured, err))
				return
			}
			timer.Reset(max(interval, guardDiskCostFactor*time.Since(started)))
		}
	})
}

func (guard *Guard) checkFree() error {
	free, err := guard.probes.free()
	if err != nil {
		return errors.Join(ErrUsageUnmeasured, err)
	}
	if free < guard.limits.MinFreeDiskBytes {
		return &LimitError{Resource: ResourceFreeDisk, Limit: guard.limits.MinFreeDiskBytes}
	}
	return nil
}

func (guard *Guard) checkLoad() error {
	usage, err := guard.probes.load()
	if err != nil {
		return errors.Join(ErrUsageUnmeasured, err)
	}
	if guard.limits.MaxProcesses > 0 && usage.Processes > guard.limits.MaxProcesses {
		return &LimitError{Resource: ResourceProcesses, Limit: uint64(guard.limits.MaxProcesses)}
	}
	if guard.limits.MaxMemoryBytes > 0 && usage.MemoryBytes > guard.limits.MaxMemoryBytes {
		return &LimitError{Resource: ResourceMemory, Limit: guard.limits.MaxMemoryBytes}
	}
	return nil
}

func (guard *Guard) storageCheck(existing diskUsage) func(context.Context) error {
	allowed, large := unlimitedWhenZero(guard.limits.MaxDiskBytes), existing.large
	if guard.limits.MaxDiskBytes > 0 {
		allowed = max(allowed, existing.total+min(fullSessionHeadroom, allowed/fullSessionHeadroomShare))
	}
	return func(ctx context.Context) error {
		usage, err := guard.probes.disk(ctx)
		if err != nil {
			return errors.Join(ErrUsageUnmeasured, err)
		}
		for file, size := range usage.large {
			if size > large[file] {
				return &LimitError{Resource: ResourceFile, Limit: guard.limits.MaxFileBytes}
			}
		}
		large = usage.large
		if usage.total > allowed {
			return &LimitError{Resource: ResourceDisk, Limit: guard.limits.MaxDiskBytes}
		}
		return nil
	}
}

func unlimitedWhenZero(limit uint64) uint64 {
	if limit == 0 {
		return math.MaxUint64
	}
	return limit
}
