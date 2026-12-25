//go:build darwin || linux

package providerprocess

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	treeSetting  = "OPENLINKER_TEST_TREE"
	restlessTree = "restless"
	treePipe     = 3
)

func TestTreeHelperProcess(*testing.T) {
	role := os.Getenv(treeSetting)
	if role == "" {
		return
	}
	pipe := os.NewFile(treePipe, "pipe")
	start := func(environment []string, program string, arguments ...string) {
		child := exec.Command(program, arguments...)
		child.Env, child.ExtraFiles = environment, []*os.File{pipe}
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			os.Exit(1)
		}
	}
	depth, _ := strconv.Atoi(role)
	for range 2 * min(depth, 1) {
		start(append(os.Environ(), treeSetting+"="+strconv.Itoa(depth-1)), os.Args[0], os.Args[1:]...)
	}
	_, _ = pipe.WriteString(".")
	for role == restlessTree {
		start(nil, "/bin/sleep", "60")
		_, _ = pipe.WriteString(".")
	}
	time.Sleep(time.Minute)
}

type testClient struct {
	command *exec.Cmd
	cancel  context.CancelFunc
	pipe    heldPipe
}

func startClient(t *testing.T, role string, processes int) testClient {
	t.Helper()
	pipe, writer := holdPipe(t)
	ctx, cancel := context.WithCancel(context.Background())
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTreeHelperProcess$")
	command.Env = append(os.Environ(), treeSetting+"="+role)
	command.ExtraFiles = []*os.File{writer}
	ConfigureTree(command)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	t.Cleanup(func() {
		cancel()
		_ = command.Wait()
		if !pipe.released(time.Second) {
			t.Error("the test left programs behind")
		}
	})
	_ = pipe.reader.SetReadDeadline(time.Now().Add(startLimit))
	if _, err := io.ReadFull(pipe.reader, make([]byte, processes)); err != nil {
		t.Fatalf("the client did not start its programs: %v", err)
	}
	return testClient{command: command, cancel: cancel, pipe: pipe}
}

func TestCancelingAClientEndsEverythingItStarted(t *testing.T) {
	for name, client := range map[string]struct {
		role      string
		processes int
	}{
		"programs in their own sessions":   {role: "2", processes: 7},
		"while it keeps starting programs": {role: restlessTree, processes: 20},
	} {
		t.Run(name, func(t *testing.T) {
			stranger := startDetached(t, "/")
			client := startClient(t, client.role, client.processes)
			started := time.Now()
			client.cancel()
			if err := client.command.Wait(); err == nil {
				t.Fatal("a canceled client reported success")
			}
			if elapsed := time.Since(started); elapsed > 5*time.Second {
				t.Errorf("canceling took %s", elapsed)
			}
			if client.pipe.held() {
				t.Error("a program of the client is still running")
			}
			if !stranger.held() {
				t.Error("ended a program that the client did not start")
			}
		})
	}
}

func TestCancelingNeverStopsAProgramThatInheritedTheNumberOfTheClient(t *testing.T) {
	pipe, writer := holdPipe(t)
	parent := exec.Command("/bin/sh", "-c", "(while echo . >&3; do sleep 0.05; done) >/dev/null 2>&1 & echo $!")
	parent.ExtraFiles, parent.SysProcAttr = []*os.File{writer}, &syscall.SysProcAttr{Setpgid: true}
	number, err := parent.Output()
	if err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	stranger, err := strconv.Atoi(strings.TrimSpace(string(number)))
	if err != nil {
		t.Fatal(err)
	}
	client := exec.CommandContext(context.Background(), "/bin/sleep", "0")
	ConfigureTree(client)
	if err := client.Run(); err != nil {
		t.Fatal(err)
	}
	client.Process.Pid = stranger
	if err := client.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("a client that is gone was canceled: %v", err)
	}
	for range 3 {
		time.Sleep(200 * time.Millisecond)
		_ = pipe.reader.SetReadDeadline(time.Now().Add(startLimit))
		if _, err := pipe.reader.Read(make([]byte, 4096)); err != nil {
			t.Fatalf("a program that the client did not start was stopped: %v", err)
		}
	}
}

func TestCancelingAClientThatDoesNotRunReportsSo(t *testing.T) {
	command := exec.CommandContext(context.Background(), "/bin/sleep", "0")
	ConfigureTree(command)
	if err := command.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("before it started: %v", err)
	}
	if err := command.Run(); err != nil {
		t.Fatal(err)
	}
	if err := command.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("after it ended: %v", err)
	}
}

type fakeSystem struct {
	running []runningProcess
	steps   []string
	appears func(system *fakeSystem)
}

func (system *fakeSystem) tree() processTree {
	return processTree{
		list: func() ([]runningProcess, error) {
			if system.appears != nil {
				system.appears(system)
			}
			return slices.Clone(system.running), nil
		},
		find: func(pid int) (runningProcess, error) {
			for _, process := range system.running {
				if process.pid == pid {
					return process, nil
				}
			}
			return runningProcess{}, syscall.ESRCH
		},
		signal: func(pid int, signal syscall.Signal) error {
			system.steps = append(system.steps, fmt.Sprintf("%d %s", pid, map[syscall.Signal]string{syscall.SIGSTOP: "stop", syscall.SIGKILL: "kill"}[signal]))
			if signal == syscall.SIGKILL {
				system.running = slices.DeleteFunc(system.running, func(process runningProcess) bool { return process.pid == pid })
			}
			return nil
		},
		limit: 50 * time.Millisecond,
		pause: time.Millisecond,
	}
}

func (system *fakeSystem) require(t *testing.T, steps ...string) {
	t.Helper()
	if !slices.Equal(system.steps, steps) {
		t.Fatalf("%q instead of %q", system.steps, steps)
	}
}

const fakeRoot = 4000010

func fakeProcess(number, parent int) runningProcess {
	return runningProcess{pid: fakeRoot + number, parent: fakeRoot + parent, birth: uint64(100 + number)}
}

func fakeSteps(steps ...string) []string {
	result := make([]string, 0, len(steps))
	for _, step := range steps {
		number, _ := strconv.Atoi(step[1:])
		result = append(result, fmt.Sprintf("%d %s", fakeRoot+number, map[byte]string{'s': "stop", 'k': "kill"}[step[0]]))
	}
	return result
}

func TestATreeIsStoppedFromTheTopAndEndedFromTheBottom(t *testing.T) {
	system := &fakeSystem{running: []runningProcess{fakeProcess(0, -1), fakeProcess(3, 1), fakeProcess(1, 0), fakeProcess(2, 0), fakeProcess(9, 8), fakeProcess(8, -1)}}
	system.tree().endDescendants(fakeProcess(0, -1))
	system.require(t, fakeSteps("s0", "s1", "s2", "s3", "k3", "k2", "k1")...)
}

func TestProgramsThatAppearDuringTheSearchAreEndedToo(t *testing.T) {
	looks := 0
	system := &fakeSystem{running: []runningProcess{fakeProcess(0, -1), fakeProcess(1, 0)}, appears: func(system *fakeSystem) {
		looks++
		switch looks {
		case 2:
			system.running = append(system.running, fakeProcess(2, 1))
		case 4:
			system.running = append(system.running, fakeProcess(3, 2))
		}
	}}
	system.tree().endDescendants(fakeProcess(0, -1))
	system.require(t, fakeSteps("s0", "s1", "s2", "s3", "k3", "k2", "k1")...)
}

func TestASearchThatNeverEndsIsCutShort(t *testing.T) {
	started := 0
	system := &fakeSystem{running: []runningProcess{fakeProcess(0, -1)}, appears: func(system *fakeSystem) {
		started++
		system.running = append(system.running, fakeProcess(started, 0))
	}}
	began := time.Now()
	system.tree().endDescendants(fakeProcess(0, -1))
	if elapsed := time.Since(began); elapsed > 5*time.Second || len(system.running) != 1 || started < 2 {
		t.Fatalf("%d of %d programs still running after %s", len(system.running)-1, started, elapsed)
	}
}

func TestATreeNeverIncludesAProgramWithAnInheritedNumber(t *testing.T) {
	later := fakeProcess(1, 0)
	later.birth++
	t.Run("the client", func(t *testing.T) {
		replaced := fakeProcess(0, -1)
		replaced.birth++
		system := &fakeSystem{running: []runningProcess{replaced, fakeProcess(1, 0)}}
		system.tree().endDescendants(fakeProcess(0, -1))
		system.require(t)
	})
	t.Run("a program of the client", func(t *testing.T) {
		system := &fakeSystem{running: []runningProcess{fakeProcess(0, -1), fakeProcess(1, 0)}}
		tree := system.tree()
		find := tree.find
		tree.find = func(pid int) (runningProcess, error) {
			if pid == later.pid {
				return later, nil
			}
			return find(pid)
		}
		tree.endDescendants(fakeProcess(0, -1))
		system.require(t, fakeSteps("s0")...)
	})
	t.Run("after it was stopped", func(t *testing.T) {
		looks := 0
		system := &fakeSystem{running: []runningProcess{fakeProcess(0, -1), fakeProcess(1, 0)}, appears: func(system *fakeSystem) {
			if looks++; looks == 2 {
				system.running = []runningProcess{fakeProcess(0, -1), later, fakeProcess(2, 1)}
			}
		}}
		system.tree().endDescendants(fakeProcess(0, -1))
		system.require(t, fakeSteps("s0", "s1", "s1", "s2", "k2", "k1")...)
	})
}

func TestATreeHasEndedOnlyWhenItsProgramsAreGone(t *testing.T) {
	for name, test := range map[string]struct {
		looks   int
		failure error
	}{
		"they need a moment":               {looks: 5},
		"they cannot be read for a moment": {looks: 5, failure: syscall.EMFILE},
		"they never go":                    {looks: math.MaxInt},
	} {
		t.Run(name, func(t *testing.T) {
			system := &fakeSystem{running: []runningProcess{fakeProcess(0, -1), fakeProcess(1, 0), fakeProcess(2, 1)}}
			tree, left := system.tree(), map[int]int{}
			find, signal := tree.find, tree.signal
			tree.signal = func(pid int, number syscall.Signal) error {
				if number != syscall.SIGKILL {
					return signal(pid, number)
				}
				left[pid] = test.looks
				return nil
			}
			tree.find = func(pid int) (runningProcess, error) {
				looks, killed := left[pid]
				if !killed {
					return find(pid)
				}
				if looks == 0 {
					return runningProcess{}, syscall.ESRCH
				}
				left[pid]--
				process, err := find(pid)
				return process, errors.Join(err, test.failure)
			}
			began := time.Now()
			tree.endDescendants(fakeProcess(0, -1))
			elapsed := time.Since(began)
			remaining := left[fakeRoot+1]+left[fakeRoot+2] != 0
			if endless := test.looks == math.MaxInt; len(left) != 2 || remaining != endless || endless != (elapsed >= tree.limit) || elapsed > 5*time.Second {
				t.Fatalf("returned after %s with these programs left: %v", elapsed, left)
			}
		})
	}
}

func TestATreeIsEndedAsFarAsItIsKnown(t *testing.T) {
	system := &fakeSystem{running: []runningProcess{fakeProcess(0, -1), fakeProcess(1, 0), {pid: fakeRoot + 5, unreadable: true}}}
	tree, looks := system.tree(), 0
	list := tree.list
	tree.list = func() ([]runningProcess, error) {
		if looks++; looks > 1 {
			return nil, syscall.EMFILE
		}
		return list()
	}
	tree.endDescendants(fakeProcess(0, -1))
	system.require(t, fakeSteps("s0", "s1", "k1")...)
}
