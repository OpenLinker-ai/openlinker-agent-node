//go:build !darwin && !linux

package providerprocess

func RecordProcess(int) (ProcessRecord, error) {
	return ProcessRecord{}, ErrSandboxCheckUnavailable
}

func RecordDescendants(ProcessRecord) ([]ProcessRecord, error) {
	return nil, ErrSandboxCheckUnavailable
}

func TerminateRecorded(ProcessRecord) (bool, error) { return false, ErrSandboxCheckUnavailable }
