package providerprocess

import (
	"os"

	"golang.org/x/sys/unix"
)

func runningProcesses() ([]runningProcess, error) {
	list, err := processSnapshot()
	if err != nil {
		return nil, err
	}
	processes := make([]runningProcess, 0, len(list))
	for _, process := range list {
		if process.active() {
			processes = append(processes, process.running())
		}
	}
	return processes, nil
}

func findProcess(pid int) (runningProcess, error) {
	process, err := readProcess(pid)
	if err != nil {
		return runningProcess{}, err
	}
	if !process.active() {
		return runningProcess{}, unix.ESRCH
	}
	return process.running(), nil
}

func (process processIdentity) active() bool {
	return !process.zombie && process.pid > 1 && process.uid == uint32(os.Geteuid())
}

func (process processIdentity) running() runningProcess {
	birth := uint64(process.start.Sec)*1_000_000 + uint64(process.start.Usec)
	return runningProcess{pid: process.pid, parent: process.parent, birth: birth}
}

func bootIdentity() string { return "" }
