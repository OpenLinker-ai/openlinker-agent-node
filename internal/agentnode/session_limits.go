package agentnode

import (
	"fmt"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

const (
	maxFileSetting       = "OPENLINKER_AGENT_NODE_SESSION_MAX_FILE_MB"
	maxDiskSetting       = "OPENLINKER_AGENT_NODE_SESSION_MAX_DISK_MB"
	maxMemorySetting     = "OPENLINKER_AGENT_NODE_SESSION_MAX_MEMORY_MB"
	maxProcessesSetting  = "OPENLINKER_AGENT_NODE_SESSION_MAX_PROCESSES"
	minFreeDiskSetting   = "OPENLINKER_AGENT_NODE_SESSION_MIN_FREE_DISK_MB"
	retentionDaysSetting = "OPENLINKER_AGENT_NODE_SESSION_RETENTION_DAYS"

	defaultMaxFileMB     = 2048
	defaultMaxDiskMB     = 10240
	defaultMaxMemoryMB   = 8192
	defaultLeastMemoryMB = 1024
	defaultMaxProcesses  = 512
	defaultMinFreeDiskMB = 1024
	defaultRetentionDays = 30

	largestSizeMB        = 1 << 30
	largestProcessCount  = 1 << 20
	largestRetentionDays = 36500
)

var physicalMemory = providerprocess.PhysicalMemory

func rejectSessionLimits(get EnvLookup) error {
	for _, name := range []string{maxFileSetting, maxDiskSetting, maxMemorySetting, maxProcessesSetting, minFreeDiskSetting, retentionDaysSetting} {
		if strings.TrimSpace(get(name)) != "" {
			return fmt.Errorf("%s requires OPENLINKER_AGENT_NODE_SESSION_ISOLATION=native", name)
		}
	}
	return nil
}

func sessionLimitsFromEnv(get EnvLookup) (sessionsandbox.Limits, time.Duration, error) {
	limits, days := sessionsandbox.Limits{}, 0
	for _, setting := range []struct {
		name     string
		fallback int
		largest  int
		apply    func(int)
	}{
		{maxFileSetting, defaultMaxFileMB, largestSizeMB, func(value int) { limits.MaxFileBytes = uint64(value) << 20 }},
		{maxDiskSetting, defaultMaxDiskMB, largestSizeMB, func(value int) { limits.MaxDiskBytes = uint64(value) << 20 }},
		{maxMemorySetting, defaultMemoryMB(), largestSizeMB, func(value int) { limits.MaxMemoryBytes = uint64(value) << 20 }},
		{maxProcessesSetting, defaultMaxProcesses, largestProcessCount, func(value int) { limits.MaxProcesses = value }},
		{minFreeDiskSetting, defaultMinFreeDiskMB, largestSizeMB, func(value int) { limits.MinFreeDiskBytes = uint64(value) << 20 }},
		{retentionDaysSetting, defaultRetentionDays, largestRetentionDays, func(value int) { days = value }},
	} {
		value, err := numberOption(strings.TrimSpace(get(setting.name)), setting.fallback, setting.name)
		if err != nil {
			return sessionsandbox.Limits{}, 0, err
		}
		if value > setting.largest {
			return sessionsandbox.Limits{}, 0, fmt.Errorf("%s must be at most %d", setting.name, setting.largest)
		}
		setting.apply(value)
	}
	return limits, time.Duration(days) * 24 * time.Hour, nil
}

func defaultMemoryMB() int {
	physical, err := physicalMemory()
	if err != nil || physical == 0 {
		return defaultMaxMemoryMB
	}
	return int(max(defaultLeastMemoryMB, min(physical/2>>20, defaultMaxMemoryMB)))
}
