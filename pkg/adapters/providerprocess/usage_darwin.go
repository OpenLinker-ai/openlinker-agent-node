package providerprocess

import (
	"encoding/binary"
	"unsafe"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/libsystem"
)

const (
	resourceUsageRecordSize      = 96
	resourceUsageFootprintOffset = 72
)

func NewMeter(scope SandboxScope) (*Meter, error) {
	membership, err := newSandboxMembership(scope)
	if err != nil {
		return nil, err
	}
	resourceUsage := systemFunction("proc_pid_rusage")
	if resourceUsage == 0 {
		return nil, ErrUsageUnavailable
	}
	return newMeter(meterSource{
		snapshot: runningProcesses,
		owns: func(process runningProcess) (bool, error) {
			owned, err := membership.owns(process)
			if err == nil {
				return owned, nil
			}
			if _, lookupErr := findProcess(process.pid); processEnded(lookupErr) {
				return false, nil
			}
			return false, err
		},
		memory: func(pid int) (uint64, error) {
			record := make([]byte, resourceUsageRecordSize)
			result, _, errno := libsystem.Call(resourceUsage, uintptr(pid), 0, uintptr(unsafe.Pointer(&record[0])), 0, 0, 0)
			if int32(result) != 0 {
				return 0, errno
			}
			return binary.LittleEndian.Uint64(record[resourceUsageFootprintOffset:]), nil
		},
	}), nil
}
