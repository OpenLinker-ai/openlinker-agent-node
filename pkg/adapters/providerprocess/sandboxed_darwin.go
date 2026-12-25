package providerprocess

import (
	"errors"
	"sync"
	"syscall"
	"unsafe"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/libsystem"
)

const (
	sandboxFilterPath    = uintptr(1)
	sandboxCheckNoReport = uintptr(0x40000000)
	rememberedProcesses  = 4096
)

var (
	errSandboxCheckFailed = errors.New("session sandbox membership is unreadable")
	systemFunction        = libsystem.Symbol
)

type sandboxRule struct {
	operation *byte
	path      *byte
	denied    bool
}

type sandboxMembership struct {
	SandboxScope
	function uintptr
	rules    []sandboxRule
	mu       sync.Mutex
	known    map[processKey]bool
}

func newSandboxMembership(scope SandboxScope) (*sandboxMembership, error) {
	if err := scope.unchanged(); err != nil {
		return nil, err
	}
	membership := &sandboxMembership{SandboxScope: scope, function: systemFunction("sandbox_check"), known: map[processKey]bool{}}
	if membership.function == 0 {
		return nil, ErrSandboxCheckUnavailable
	}
	for _, operation := range []string{"file-write-data", "file-read-data"} {
		for path, denied := range map[string]bool{scope.Writable: false, scope.Hidden: true} {
			name, nameErr := syscall.BytePtrFromString(operation)
			target, pathErr := syscall.BytePtrFromString(path)
			if err := errors.Join(nameErr, pathErr); err != nil {
				return nil, err
			}
			membership.rules = append(membership.rules, sandboxRule{operation: name, path: target, denied: denied})
		}
	}
	return membership, nil
}

func (membership *sandboxMembership) denies(pid int, operation, path *byte) (bool, error) {
	filter := sandboxCheckNoReport
	if path != nil {
		filter |= sandboxFilterPath
	}
	result, _, _ := libsystem.Call(membership.function, uintptr(pid), uintptr(unsafe.Pointer(operation)), filter, uintptr(unsafe.Pointer(path)), 0, 0)
	switch int32(result) {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, errSandboxCheckFailed
	}
}

func (membership *sandboxMembership) owns(process runningProcess) (bool, error) {
	sandboxed, err := membership.denies(process.pid, nil, nil)
	if err != nil || !sandboxed {
		return false, err
	}
	membership.mu.Lock()
	defer membership.mu.Unlock()
	if owned, ok := membership.known[process.key()]; ok {
		return owned, nil
	}
	owned, err := membership.follows(process.pid)
	if err != nil {
		return false, err
	}
	if len(membership.known) >= rememberedProcesses {
		clear(membership.known)
	}
	membership.known[process.key()] = owned
	return owned, nil
}

func (membership *sandboxMembership) follows(pid int) (bool, error) {
	for _, rule := range membership.rules {
		denied, err := membership.denies(pid, rule.operation, rule.path)
		if err != nil || denied != rule.denied {
			return false, err
		}
	}
	return true, membership.unchanged()
}

func (membership *sandboxMembership) recognizes(process runningProcess) (bool, error) {
	return membership.owns(process)
}
