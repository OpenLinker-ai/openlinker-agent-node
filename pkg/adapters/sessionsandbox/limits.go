package sessionsandbox

import (
	"errors"
	"fmt"
)

type Limits struct {
	MaxFileBytes     uint64
	MaxDiskBytes     uint64
	MaxMemoryBytes   uint64
	MinFreeDiskBytes uint64
	MaxProcesses     int
}

type Resource string

const (
	ResourceFile      Resource = "file"
	ResourceDisk      Resource = "disk"
	ResourceMemory    Resource = "memory"
	ResourceProcesses Resource = "processes"
	ResourceFreeDisk  Resource = "free_disk"
)

var ErrUsageUnmeasured = errors.New("the resource use of this task could not be measured, so it was stopped")

type LimitError struct {
	Resource Resource
	Limit    uint64
}

func (limit *LimitError) Error() string {
	size := fmt.Sprintf("%d MB", limit.Limit>>20)
	switch limit.Resource {
	case ResourceFile:
		return "a single file uses more than the " + size + " of disk space allowed by this Agent"
	case ResourceDisk:
		return "the files of this conversation grew past the " + size + " limit set by this Agent"
	case ResourceMemory:
		return "memory use passed the " + size + " limit set by this Agent"
	case ResourceProcesses:
		return fmt.Sprintf("the task ran more than the %d processes allowed by this Agent", limit.Limit)
	default:
		return "the disk of the Agent host is nearly full: less than its reserve of " + size + " is free, or hardly any more files fit on it"
	}
}

func (limits Limits) validate() error {
	if limits.MaxProcesses < 0 {
		return errors.New("SESSION_MAX_PROCESSES must not be negative")
	}
	return nil
}
