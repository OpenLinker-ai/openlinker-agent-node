package providerprocess

import (
	"bufio"
	"bytes"
	"io/fs"
	"strconv"
	"strings"
)

func NewMeter(SandboxScope) (*Meter, error) {
	return newMeter(meterSource{
		snapshot: runningProcesses,
		owns:     func(runningProcess) (bool, error) { return false, nil },
		memory:   func(pid int) (uint64, error) { return inspectProcess(pid, linuxProcessMemory) },
	}), nil
}

func linuxProcessMemory(directory string) (uint64, error) {
	if proportional, err := sumKilobytes(directory+"/smaps_rollup", "Pss_Anon:", "Pss_Shmem:", "SwapPss:"); err == nil {
		return proportional, nil
	}
	return sumKilobytes(directory+"/status", "RssAnon:", "RssShmem:", "VmSwap:")
}

func sumKilobytes(path string, names ...string) (uint64, error) {
	raw, err := readProcessFile(path)
	if err != nil {
		return 0, err
	}
	total, found := uint64(0), 0
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		for _, name := range names {
			if fields[0] == name {
				value, err := strconv.ParseUint(fields[1], 10, 64)
				if err != nil {
					return 0, err
				}
				total += value << 10
				found++
			}
		}
	}
	if found < len(names) {
		return 0, fs.ErrNotExist
	}
	return total, nil
}
