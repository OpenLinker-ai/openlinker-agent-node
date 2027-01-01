//go:build darwin || linux

package providerprocess

import "os"

func RecordProcess(pid int) (ProcessRecord, error) {
	process, err := findProcess(pid)
	if processEnded(err) || err == nil && process.unreadable {
		return ProcessRecord{}, ErrProcessEnded
	}
	if err != nil {
		return ProcessRecord{}, err
	}
	return ProcessRecord{PID: pid, Birth: process.birth, Boot: bootIdentity()}, nil
}

func RecordDescendants(parent ProcessRecord) ([]ProcessRecord, error) {
	processes, err := runningProcesses()
	if err != nil {
		return nil, err
	}
	records := []ProcessRecord{}
	for _, process := range descendants(processes, map[processKey]bool{{pid: parent.PID, birth: parent.Birth}: true}) {
		records = append(records, ProcessRecord{PID: process.pid, Birth: process.birth, Boot: parent.Boot})
	}
	return records, nil
}

func TerminateRecorded(record ProcessRecord) (bool, error) {
	if record.PID <= 1 || record.PID == os.Getpid() || record.Birth == 0 || record.Boot != bootIdentity() {
		return false, nil
	}
	tree := systemTree()
	tree.limit = sandboxSweepLimit
	return tree.end(runningProcess{pid: record.PID, birth: record.Birth})
}
