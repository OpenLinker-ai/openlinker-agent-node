//go:build darwin || linux

package providerprocess

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestUsageHelperProcess(t *testing.T) {
	megabytes, err := strconv.Atoi(os.Getenv("OPENLINKER_USAGE_HELPER_MB"))
	if err != nil {
		return
	}
	block := make([]byte, megabytes<<20)
	for index := range block {
		block[index] = byte(index*31 + index>>12)
	}
	mapped, _ := strconv.Atoi(os.Getenv("OPENLINKER_USAGE_HELPER_MAPPED_MB"))
	if err := readMappedFile(mapped << 20); err != nil {
		t.Fatal(err)
	}
	children := []*exec.Cmd{}
	count, _ := strconv.Atoi(os.Getenv("OPENLINKER_USAGE_HELPER_CHILDREN"))
	for range count {
		child := exec.Command("/bin/sleep", "30")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		children = append(children, child)
	}
	_, _ = os.Stdout.WriteString("HELPER_READY\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
	for _, child := range children {
		_ = child.Process.Kill()
		_ = child.Wait()
	}
	if block[len(block)-1] == 1 && megabytes < 0 {
		t.Fatal("unreachable")
	}
}

func readMappedFile(size int) error {
	if size == 0 {
		return nil
	}
	file, err := os.CreateTemp("", "usage-helper-")
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if err := errors.Join(os.Remove(file.Name()), file.Truncate(int64(size))); err != nil {
		return err
	}
	content, err := syscall.Mmap(int(file.Fd()), 0, size, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return err
	}
	for index := 0; index < size; index += 4096 {
		if content[index] != 0 {
			return errors.New("the mapped file is not empty")
		}
	}
	return nil
}

func startUsageHelper(t *testing.T, megabytes, children int, environment ...string) *exec.Cmd {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestUsageHelperProcess$")
	command.Env = append(os.Environ(), "OPENLINKER_USAGE_HELPER_MB="+strconv.Itoa(megabytes), "OPENLINKER_USAGE_HELPER_CHILDREN="+strconv.Itoa(children))
	command.Env = append(command.Env, environment...)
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
	t.Cleanup(func() { _ = stdin.Close(); _ = command.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "HELPER_READY" {
		t.Fatalf("helper did not start: %q %v", line, err)
	}
	return command
}

func usageScope(t *testing.T) SandboxScope {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scope := SandboxScope{Writable: filepath.Join(base, "workspace"), Hidden: filepath.Join(base, "lock")}
	if err := os.Mkdir(scope.Writable, 0o700); err != nil {
		t.Fatal(err)
	}
	return locked(t, scope)
}

func TestMeterCountsMemoryAndProcessesOfTheTree(t *testing.T) {
	base, grown := measureOnce(t, startUsageHelper(t, 1, 0)), measureOnce(t, startUsageHelper(t, 160, 3))
	if base.Processes != 1 || grown.Processes != 4 {
		t.Fatalf("process counts: %d %d", base.Processes, grown.Processes)
	}
	if grown.MemoryBytes < base.MemoryBytes+(120<<20) || grown.MemoryBytes > base.MemoryBytes+(1<<30) {
		t.Fatalf("memory was not attributed: base=%d grown=%d", base.MemoryBytes, grown.MemoryBytes)
	}
}

func measureOnce(t *testing.T, command *exec.Cmd) Usage {
	t.Helper()
	meter, err := NewMeter(usageScope(t))
	if err != nil {
		t.Fatal(err)
	}
	meter.Track(command.Process.Pid)
	usage, err := meter.Measure()
	if err != nil {
		t.Fatal(err)
	}
	return usage
}

func TestMeterLeavesOutMappedFiles(t *testing.T) {
	base := measureOnce(t, startUsageHelper(t, 1, 0))
	reader := measureOnce(t, startUsageHelper(t, 1, 0, "OPENLINKER_USAGE_HELPER_MAPPED_MB=200"))
	if base.MemoryBytes == 0 || reader.MemoryBytes > base.MemoryBytes+(40<<20) {
		t.Fatalf("a mapped file counts as memory: %d instead of %d", reader.MemoryBytes, base.MemoryBytes)
	}
}

func TestMeterIgnoresFinishedAndUnrelatedProcesses(t *testing.T) {
	unrelated := startUsageHelper(t, 1, 2)
	finished := exec.Command("/bin/sleep", "0")
	if err := finished.Run(); err != nil {
		t.Fatal(err)
	}
	meter, err := NewMeter(usageScope(t))
	if err != nil {
		t.Fatal(err)
	}
	meter.Track(finished.Process.Pid)
	usage, err := meter.Measure()
	if err != nil || usage.Processes != 0 || usage.MemoryBytes != 0 {
		t.Fatalf("unrelated process %d counted: %+v %v", unrelated.Process.Pid, usage, err)
	}
}

const (
	fakeClient = 4000000
	fakeTool   = 4000001
)

type fakeProcesses struct {
	list []runningProcess
	err  error
}

func (processes *fakeProcesses) meter() *Meter {
	return newMeter(meterSource{
		snapshot: func() ([]runningProcess, error) { return processes.list, processes.err },
		owns:     func(runningProcess) (bool, error) { return false, nil },
		memory:   func(int) (uint64, error) { return 1 << 20, nil },
	})
}

func (processes *fakeProcesses) require(t *testing.T, meter *Meter, step string, count int) {
	t.Helper()
	usage, err := meter.Measure()
	if err != nil || usage != (Usage{Processes: count, MemoryBytes: uint64(count) << 20}) {
		t.Fatalf("%s: %+v %v, want %d processes", step, usage, err, count)
	}
}

func (processes *fakeProcesses) requireUnavailable(t *testing.T, meter *Meter, step string) {
	t.Helper()
	if usage, err := meter.Measure(); !errors.Is(err, ErrUsageUnavailable) {
		t.Fatalf("%s: %+v %v, want unavailable usage", step, usage, err)
	}
}

func TestMeterCountsAClientThatCouldNotBeSeenAtFirst(t *testing.T) {
	node := runningProcess{pid: os.Getpid(), parent: 1, birth: 1}
	client := runningProcess{pid: fakeClient, parent: os.Getpid(), birth: 7}
	tool := runningProcess{pid: fakeTool, parent: fakeClient, birth: 8}
	broken := errors.New("unreadable")
	t.Run("recovers", func(t *testing.T) {
		processes := &fakeProcesses{err: broken}
		meter := processes.meter()
		meter.Track(fakeClient)
		processes.requireUnavailable(t, meter, "first snapshot fails")
		processes.list, processes.err = nil, nil
		processes.requireUnavailable(t, meter, "a snapshot without this process")
		processes.list = []runningProcess{node, client, tool}
		processes.require(t, meter, "snapshots work again", 2)
		processes.err = broken
		processes.requireUnavailable(t, meter, "a later snapshot fails")
		processes.err = nil
		processes.require(t, meter, "after the later failure", 2)
	})
	t.Run("never seen", func(t *testing.T) {
		processes := &fakeProcesses{err: broken}
		meter := processes.meter()
		meter.Track(fakeClient)
		for range 5 {
			processes.requireUnavailable(t, meter, "no snapshot works")
		}
	})
	t.Run("ended early", func(t *testing.T) {
		processes := &fakeProcesses{list: []runningProcess{node}}
		meter := processes.meter()
		meter.Track(fakeClient)
		processes.require(t, meter, "the client has already ended", 0)
		processes.list = []runningProcess{node, client, tool}
		processes.require(t, meter, "its number belongs to a later program", 0)
	})
	t.Run("unreadable", func(t *testing.T) {
		processes := &fakeProcesses{list: []runningProcess{node, {pid: fakeClient, unreadable: true}}}
		meter := processes.meter()
		meter.Track(fakeClient)
		for range 3 {
			processes.requireUnavailable(t, meter, "the client runs but cannot be inspected")
		}
		processes.list = []runningProcess{node, client, {pid: fakeTool, unreadable: true}}
		processes.require(t, meter, "only another program cannot be inspected", 1)
	})
	t.Run("another program", func(t *testing.T) {
		stranger := client
		stranger.parent = 1
		processes := &fakeProcesses{list: []runningProcess{node, stranger, tool}}
		meter := processes.meter()
		meter.Track(fakeClient)
		processes.require(t, meter, "the number belongs to a program that Node did not start", 0)
	})
	t.Run("number used again", func(t *testing.T) {
		processes := &fakeProcesses{list: []runningProcess{node, client, tool}}
		meter := processes.meter()
		meter.Track(fakeClient)
		processes.require(t, meter, "running", 2)
		later := client
		later.birth = 9
		processes.list = []runningProcess{node, later}
		processes.require(t, meter, "the number was given to a later program", 0)
	})
}

func TestMeterReportsAClientThatCanNoLongerBeInspected(t *testing.T) {
	const unavailable = -1
	node := runningProcess{pid: os.Getpid(), parent: 1, birth: 1}
	client := runningProcess{pid: fakeClient, parent: os.Getpid(), birth: 7}
	tool := runningProcess{pid: fakeTool, parent: fakeClient, birth: 8}
	unreadableClient := runningProcess{pid: fakeClient, unreadable: true}
	unreadableOther := runningProcess{pid: fakeTool + 1, unreadable: true}
	later := runningProcess{pid: fakeClient, parent: 1, birth: 9}
	type step struct {
		what string
		list []runningProcess
		want int
	}
	running := step{"the client runs", []runningProcess{node, client, tool}, 2}
	unreadable := step{"the client cannot be inspected", []runningProcess{node, unreadableClient, tool}, unavailable}
	for name, steps := range map[string][]step{
		"for a while":                     {running, unreadable, unreadable, unreadable, running, unreadable, running},
		"until the end":                   {running, unreadable, unreadable, unreadable, unreadable, unreadable},
		"before it ends":                  {running, unreadable, {"the client has ended", []runningProcess{node}, 0}},
		"but it ended normally":           {running, {"the client has ended", []runningProcess{node}, 0}, {"nothing runs", []runningProcess{node}, 0}},
		"but it is another program":       {running, {"another program is unreadable", []runningProcess{node, client, tool, unreadableOther}, 2}},
		"but its number was given away":   {running, {"a later program has the number", []runningProcess{node, later}, 0}, {"that program is unreadable", []runningProcess{node, unreadableClient}, 0}},
		"but a hidden program is next":    {running, {"the client has ended", []runningProcess{node}, 0}, {"an unreadable program has its number", []runningProcess{node, unreadableClient}, 0}},
		"and another program has a child": {running, {"both are unreadable", []runningProcess{node, unreadableClient, tool, unreadableOther}, unavailable}, running},
		"and the list lacks both":         {running, {"the list lacks this process and the client", []runningProcess{tool}, unavailable}, running},
	} {
		t.Run(name, func(t *testing.T) {
			processes := &fakeProcesses{}
			meter := processes.meter()
			meter.Track(fakeClient)
			for _, step := range steps {
				processes.list = step.list
				if step.want == unavailable {
					processes.requireUnavailable(t, meter, step.what)
				} else {
					processes.require(t, meter, step.what, step.want)
				}
			}
		})
	}
	t.Run("while the next client starts", func(t *testing.T) {
		next := runningProcess{pid: fakeTool + 2, parent: os.Getpid(), birth: 10}
		processes := &fakeProcesses{list: running.list}
		meter := processes.meter()
		meter.Track(fakeClient)
		processes.require(t, meter, "the first client runs", 2)
		meter.Track(next.pid)
		processes.list = []runningProcess{node, unreadableClient, next}
		processes.requireUnavailable(t, meter, "the first client cannot be inspected")
		processes.list = []runningProcess{node, next}
		processes.require(t, meter, "only the next client runs", 1)
		processes.list = []runningProcess{node, next, unreadableClient}
		processes.require(t, meter, "an unreadable program has the number of the first client", 1)
	})
}

func TestMeterMayTrackWhileMeasuring(t *testing.T) {
	command := startUsageHelper(t, 1, 0)
	meter, err := NewMeter(usageScope(t))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			meter.Track(command.Process.Pid)
		}
	}()
	for range 20 {
		if _, err := meter.Measure(); err != nil {
			t.Fatal(err)
		}
	}
	<-done
}

func TestMeterStaysCheapEnoughToPoll(t *testing.T) {
	command := startUsageHelper(t, 1, 0)
	meter, err := NewMeter(usageScope(t))
	if err != nil {
		t.Fatal(err)
	}
	meter.Track(command.Process.Pid)
	started := time.Now()
	for range 10 {
		if _, err := meter.Measure(); err != nil {
			t.Fatal(err)
		}
	}
	average := time.Since(started) / 10
	t.Logf("average measurement %s", average)
	if average > 150*time.Millisecond {
		t.Fatalf("measurement takes %s", average)
	}
}
