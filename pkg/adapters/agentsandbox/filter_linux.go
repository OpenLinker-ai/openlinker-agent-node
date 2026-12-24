package agentsandbox

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"

	"golang.org/x/sys/unix"
)

const (
	systemCallNumber       = 0
	systemCallArchitecture = 4
	compatibilityCalls     = 0x40000000
)

var deniedCalls = []uint32{
	unix.SYS_KEYCTL, unix.SYS_ADD_KEY, unix.SYS_REQUEST_KEY,
	unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_USERFAULTFD,
	unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER,
}

func kernelFilter() ([]byte, error) {
	architecture, known := map[string]uint32{"amd64": unix.AUDIT_ARCH_X86_64, "arm64": unix.AUDIT_ARCH_AARCH64}[runtime.GOARCH]
	if !known {
		return nil, errors.New("the agent sandbox supports amd64 and arm64 only")
	}
	load := func(offset uint32) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offset}
	}
	answer := func(value uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: value} }
	refuse := answer(unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM))
	program := []unix.SockFilter{
		load(systemCallArchitecture),
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 1, K: architecture},
		answer(unix.SECCOMP_RET_KILL_PROCESS),
		load(systemCallNumber),
		{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, Jf: 1, K: compatibilityCalls},
		refuse,
	}
	for _, number := range deniedCalls {
		program = append(program, unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: number}, refuse)
	}
	program = append(program, answer(unix.SECCOMP_RET_ALLOW))
	encoded := &bytes.Buffer{}
	err := binary.Write(encoded, binary.NativeEndian, program)
	return encoded.Bytes(), err
}
