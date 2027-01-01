package providerprocess

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	statStateField   = 0
	statParentField  = 1
	statThreadsField = 17
	statBirthField   = 19
)

var (
	readProcessFile = os.ReadFile
	listThreads     = threadDirectories
)

func processDirectory(pid int) string { return "/proc/" + strconv.Itoa(pid) }

func threadDirectories(pid int) []string {
	directories, _ := filepath.Glob(processDirectory(pid) + "/task/*")
	return directories
}

func runningProcesses() ([]runningProcess, error) {
	directory, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	names, err := directory.Readdirnames(-1)
	_ = directory.Close()
	if err != nil {
		return nil, err
	}
	processes := make([]runningProcess, 0, len(names))
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		process, err := findProcess(pid)
		if processEnded(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		processes = append(processes, process)
	}
	return processes, nil
}

func findProcess(pid int) (runningProcess, error) {
	raw, err := readProcessFile(processDirectory(pid) + "/stat")
	if err != nil && !errors.Is(err, fs.ErrPermission) {
		return runningProcess{}, err
	}
	process, running := parseProcessStat(pid, raw)
	if !running {
		return runningProcess{}, syscall.ESRCH
	}
	return process, nil
}

func parseProcessStat(pid int, raw []byte) (process runningProcess, running bool) {
	fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
	if len(fields) <= statBirthField {
		return runningProcess{pid: pid, unreadable: true}, true
	}
	parent, parentErr := strconv.Atoi(fields[statParentField])
	threads, threadsErr := strconv.Atoi(fields[statThreadsField])
	birth, birthErr := strconv.ParseUint(fields[statBirthField], 10, 64)
	if parentErr != nil || threadsErr != nil || birthErr != nil {
		return runningProcess{pid: pid, unreadable: true}, true
	}
	if state := fields[statStateField]; state == "X" || state == "Z" && threads < 2 {
		return runningProcess{}, false
	}
	return runningProcess{pid: pid, parent: parent, birth: birth}, true
}

func inspectProcess[T any](pid int, inspect func(directory string) (T, error)) (T, error) {
	result, err := inspect(processDirectory(pid))
	if !processEnded(err) && !errors.Is(err, syscall.EINVAL) {
		return result, err
	}
	for _, thread := range listThreads(pid) {
		if found, threadErr := inspect(thread); threadErr == nil {
			return found, nil
		}
	}
	return result, err
}

func bootIdentity() string {
	boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	namespace, _ := os.Readlink("/proc/self/ns/pid")
	return strings.TrimSpace(string(boot)) + " " + namespace
}
