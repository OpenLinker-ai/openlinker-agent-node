package providerprocess

import (
	"errors"
	"maps"
	"os"
	"sync"
)

var ErrUsageUnavailable = errors.New("session process usage is unavailable")

type Usage struct {
	Processes   int
	MemoryBytes uint64
}

type meterSource struct {
	snapshot func() ([]runningProcess, error)
	owns     func(runningProcess) (bool, error)
	memory   func(int) (uint64, error)
}

type Meter struct {
	source  meterSource
	mu      sync.Mutex
	started map[int]bool
	roots   map[int]uint64
}

func newMeter(source meterSource) *Meter {
	return &Meter{source: source, started: map[int]bool{}, roots: map[int]uint64{}}
}

func (meter *Meter) Track(pid int) {
	meter.mu.Lock()
	defer meter.mu.Unlock()
	meter.started[pid] = true
}

func (meter *Meter) Measure() (Usage, error) {
	meter.mu.Lock()
	defer meter.mu.Unlock()
	processes, err := meter.source.snapshot()
	if err != nil {
		return Usage{}, errors.Join(ErrUsageUnavailable, err)
	}
	if !meter.identify(processes) {
		return Usage{}, ErrUsageUnavailable
	}
	members, err := meter.members(processes)
	if err != nil {
		return Usage{}, errors.Join(ErrUsageUnavailable, err)
	}
	usage := Usage{}
	for pid := range members {
		memory, err := meter.source.memory(pid)
		if err != nil {
			if processEnded(err) {
				continue
			}
			return Usage{}, errors.Join(ErrUsageUnavailable, err)
		}
		usage.Processes++
		usage.MemoryBytes += memory
	}
	return usage, nil
}

func (meter *Meter) identify(processes []runningProcess) (complete bool) {
	own, running := os.Getpid(), map[int]bool{}
	for _, process := range processes {
		if process.unreadable && meter.tracks(process.pid) {
			return false
		}
		running[process.pid] = true
	}
	if !running[own] {
		return false
	}
	maps.DeleteFunc(meter.roots, func(pid int, _ uint64) bool { return !running[pid] })
	for _, process := range processes {
		if birth, identified := meter.roots[process.pid]; identified && birth != process.birth {
			delete(meter.roots, process.pid)
		}
		if meter.started[process.pid] && process.parent == own {
			meter.roots[process.pid] = process.birth
		}
	}
	clear(meter.started)
	return true
}

func (meter *Meter) tracks(pid int) bool {
	_, identified := meter.roots[pid]
	return identified || meter.started[pid]
}

func (meter *Meter) members(processes []runningProcess) (map[int]bool, error) {
	children := map[int][]int{}
	members := map[int]bool{}
	pending := []int{}
	for _, process := range processes {
		children[process.parent] = append(children[process.parent], process.pid)
		_, owned := meter.roots[process.pid]
		if !owned {
			var err error
			if owned, err = meter.source.owns(process); err != nil {
				return nil, err
			}
		}
		if owned {
			members[process.pid] = true
			pending = append(pending, process.pid)
		}
	}
	for len(pending) > 0 {
		parent := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, child := range children[parent] {
			if !members[child] {
				members[child] = true
				pending = append(pending, child)
			}
		}
	}
	return members, nil
}
