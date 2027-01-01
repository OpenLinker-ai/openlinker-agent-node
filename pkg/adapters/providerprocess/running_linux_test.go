package providerprocess

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const firstThreadSetting = "OPENLINKER_TEST_END_FIRST_THREAD_MB"

func init() {
	megabytes, err := strconv.Atoi(os.Getenv(firstThreadSetting))
	if err != nil {
		return
	}
	debug.SetGCPercent(-1)
	block := make([]byte, megabytes<<20)
	for index := range block {
		block[index] = byte(index)
	}
	go func() {
		_, _ = os.Stdout.WriteString("HELPER_READY\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(int(block[0]))
	}()
	_, _, _ = syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}

func startWithoutFirstThread(t *testing.T, megabytes int) *exec.Cmd {
	t.Helper()
	command := exec.Command(os.Args[0])
	command.Env = append(os.Environ(), firstThreadSetting+"="+strconv.Itoa(megabytes))
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = errors.Join(stdin.Close(), command.Process.Kill(), command.Wait()) })
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "HELPER_READY\n" {
		t.Fatalf("the program did not start: %q %v", line, err)
	}
	for deadline := time.Now().Add(startLimit); ; time.Sleep(10 * time.Millisecond) {
		raw, err := os.ReadFile("/proc/" + strconv.Itoa(command.Process.Pid) + "/stat")
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("the first thread did not end: %q %v", raw, err)
		}
		if strings.Contains(string(raw), ") Z ") {
			return command
		}
	}
}

func TestAProcessWithoutItsFirstThreadIsStillRunning(t *testing.T) {
	command := startWithoutFirstThread(t, 64)
	usage := measureOnce(t, command)
	if usage.Processes != 1 || usage.MemoryBytes < 64<<20 {
		t.Fatalf("its use was not counted: %+v", usage)
	}
	process, err := findProcess(command.Process.Pid)
	if err != nil || process.parent != os.Getpid() {
		t.Fatalf("it was taken for ended: %+v %v", process, err)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(startLimit); ; time.Sleep(10 * time.Millisecond) {
		if _, err := findProcess(command.Process.Pid); processEnded(err) {
			return
		} else if err != nil || time.Now().After(deadline) {
			t.Fatalf("it was not taken for ended: %v", err)
		}
	}
}

func TestAProcessIsRunningEndedOrUnreadable(t *testing.T) {
	stat := func(state string, threads int) string {
		return "42 (a) b) " + state + " 7 " + strings.Repeat("0 ", 15) + strconv.Itoa(threads) + " 0 99 0"
	}
	for raw, want := range map[string]*runningProcess{
		stat("S", 1):       {pid: 42, parent: 7, birth: 99},
		stat("T", 3):       {pid: 42, parent: 7, birth: 99},
		stat("Z", 2):       {pid: 42, parent: 7, birth: 99},
		stat("Z", 1):       nil,
		stat("Z", 0):       nil,
		stat("X", 1):       nil,
		"":                 {pid: 42, unreadable: true},
		"42 (cut off":      {pid: 42, unreadable: true},
		"42 (cut off) S 7": {pid: 42, unreadable: true},
		strings.Replace(stat("S", 1), "99", "later", 1): {pid: 42, unreadable: true},
	} {
		process, listed := parseProcessStat(42, []byte(raw))
		if listed != (want != nil) || listed && process != *want {
			t.Errorf("%q: %+v %v", raw, process, listed)
		}
	}
}

func TestAnIncompleteProcessListIsAnError(t *testing.T) {
	other := "/proc/" + strconv.Itoa(os.Getppid()) + "/stat"
	for _, test := range []struct {
		failure                error
		unreadable, incomplete bool
	}{
		{failure: fs.ErrNotExist}, {failure: syscall.ESRCH}, {failure: syscall.EACCES, unreadable: true}, {failure: syscall.EPERM, unreadable: true},
		{failure: syscall.EMFILE, incomplete: true}, {failure: syscall.ENFILE, incomplete: true}, {failure: syscall.ENOMEM, incomplete: true}, {failure: syscall.EIO, incomplete: true},
	} {
		t.Run(test.failure.Error(), func(t *testing.T) {
			replaceProcessFiles(t, nil, map[string]error{other: test.failure})
			processes, err := runningProcesses()
			if (err != nil) != test.incomplete || test.incomplete && !errors.Is(err, test.failure) {
				t.Fatalf("%d processes %v", len(processes), err)
			}
			if listed := slices.Contains(processes, runningProcess{pid: os.Getppid(), unreadable: true}); listed != test.unreadable {
				t.Fatalf("listed as unreadable: %v", listed)
			}
			process, err := findProcess(os.Getppid())
			if test.unreadable && (err != nil || !process.unreadable) || !test.unreadable && !errors.Is(err, test.failure) {
				t.Fatalf("found %+v %v", process, err)
			}
		})
	}
}
