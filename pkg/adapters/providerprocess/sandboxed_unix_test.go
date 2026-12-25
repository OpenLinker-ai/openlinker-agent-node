//go:build darwin || linux

package providerprocess

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
)

const startLimit = 30 * time.Second

var errForeignProgram = errors.New("a test tried to end a program that was running before it")

func init() {
	test, err := findProcess(os.Getpid())
	if err != nil {
		panic(err)
	}
	sendSignal = func(pid int, signal syscall.Signal) error {
		if target, err := findProcess(max(pid, -pid)); err == nil && target.birth < test.birth {
			return errForeignProgram
		}
		return syscall.Kill(pid, signal)
	}
}

type heldPipe struct{ reader *os.File }

func (pipe heldPipe) released(limit time.Duration) bool {
	_ = pipe.reader.SetReadDeadline(time.Now().Add(limit))
	_, err := io.Copy(io.Discard, pipe.reader)
	return err == nil
}

func (pipe heldPipe) held() bool { return !pipe.released(100 * time.Millisecond) }

func holdPipe(t *testing.T) (heldPipe, *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = errors.Join(reader.Close(), writer.Close()) })
	return heldPipe{reader: reader}, writer
}

func sandboxFixture(t *testing.T) (SandboxScope, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scope := SandboxScope{Writable: filepath.Join(base, "session", "workspace"), Hidden: filepath.Join(base, "session", "control.lock")}
	if err := os.MkdirAll(scope.Writable, 0o700); err != nil {
		t.Fatal(err)
	}
	return locked(t, scope), base
}

func locked(t *testing.T, scope SandboxScope) SandboxScope {
	t.Helper()
	lock, err := appfiles.AcquireLock(scope.Hidden)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	scope.Lock = lock
	return scope
}

func startDetached(t *testing.T, directory string, sandbox ...string) heldPipe {
	t.Helper()
	const script = `(/usr/bin/env -i /bin/sh -c 'cd "$1" && echo started && exec >/dev/null 2>&1 && while echo . >&3; do /bin/sleep 1; done' sh "$1" &)`
	pipe, writer := holdPipe(t)
	arguments := append(append([]string{}, sandbox...), "/bin/sh", "-c", script, "sh", directory)
	command := exec.Command(arguments[0], arguments[1:]...)
	command.ExtraFiles = []*os.File{writer}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	line, err := bufio.NewReader(output).ReadString('\n')
	if err = errors.Join(err, command.Wait()); err != nil || line != "started\n" {
		t.Fatalf("%v: %q %v", sandbox, line, err)
	}
	return pipe
}

func TestTerminateSandboxedEndsOnlyThisSession(t *testing.T) {
	requireSandbox(t)
	scope, base := sandboxFixture(t)
	leftovers := []heldPipe{startDetached(t, "/", sessionSandbox(scope)...), startDetached(t, "/", sessionSandbox(scope)...)}
	survivors := map[string]heldPipe{
		"a program of the seller":        startDetached(t, "/"),
		"a program in the workspace":     startDetached(t, scope.Writable),
		"a program beside the workspace": startDetached(t, base),
	}
	for name, sandbox := range foreignSandboxes(t, scope) {
		survivors[name] = startDetached(t, scope.Writable, sandbox...)
	}
	recognized, err := SandboxRecognized(scope)
	if err != nil || !recognized {
		t.Fatalf("the sandbox of the session was not recognized: %v %v", recognized, err)
	}
	count, err := TerminateSandboxed(context.Background(), scope)
	if err != nil || count < len(leftovers) {
		t.Fatalf("ended %d programs: %v", count, err)
	}
	for _, leftover := range leftovers {
		if !leftover.released(time.Second) {
			t.Fatal("a program of the session is still running")
		}
	}
	for name, survivor := range survivors {
		if !survivor.held() {
			t.Errorf("ended %s", name)
		}
	}
	if recognized, err := SandboxRecognized(scope); err != nil || recognized {
		t.Fatalf("something else was taken for the session: %v %v", recognized, err)
	}
	if count, err = TerminateSandboxed(context.Background(), scope); err != nil || count != 0 {
		t.Fatalf("the second pass ended %d programs: %v", count, err)
	}
}

func TestTerminateSandboxedWorksWhateverACommandDidToItsWorkspace(t *testing.T) {
	requireSandbox(t)
	for name, commands := range closedWorkspaces {
		t.Run(name, func(t *testing.T) {
			scope, base := sandboxFixture(t)
			leftover, stranger := startDetached(t, "/", sessionSandbox(scope)...), startDetached(t, base)
			closeWith(t, scope.Writable, commands...)
			count, err := TerminateSandboxed(context.Background(), scope)
			if err != nil || count == 0 || !leftover.released(time.Second) {
				t.Fatalf("a closed workspace hid a process of the session: count=%d err=%v", count, err)
			}
			if !stranger.held() {
				t.Fatal("ended a program of somebody else")
			}
		})
	}
}

func TestNothingIsEndedOnceTheSessionIsGoneOrReplaced(t *testing.T) {
	requireSandbox(t)
	replace := func(path string, create func(string) error) error {
		return errors.Join(create(path+"-new"), os.RemoveAll(path), os.Rename(path+"-new", path))
	}
	file := func(path string) error { return os.WriteFile(path, nil, 0o600) }
	link := func(path string) error { return os.Symlink("/dev/null", path) }
	directory := func(path string) error { return os.Mkdir(path, 0o700) }
	for name, change := range map[string]func(SandboxScope) error{
		"the session was removed":        func(scope SandboxScope) error { return os.RemoveAll(filepath.Dir(scope.Hidden)) },
		"the workspace was removed":      func(scope SandboxScope) error { return os.RemoveAll(scope.Writable) },
		"the workspace is a link":        func(scope SandboxScope) error { return replace(scope.Writable, link) },
		"the workspace is a file":        func(scope SandboxScope) error { return replace(scope.Writable, file) },
		"the lock was removed":           func(scope SandboxScope) error { return os.Remove(scope.Hidden) },
		"the lock is a link":             func(scope SandboxScope) error { return replace(scope.Hidden, link) },
		"the lock is a directory":        func(scope SandboxScope) error { return replace(scope.Hidden, directory) },
		"another session took its place": func(scope SandboxScope) error { return replace(scope.Hidden, file) },
	} {
		t.Run(name, func(t *testing.T) {
			scope, _ := sandboxFixture(t)
			startDetached(t, "/", sessionSandbox(scope)...)
			sweep, err := newSandboxSweep(scope)
			if err != nil {
				t.Fatal(err)
			}
			if err := change(scope); err != nil {
				t.Fatal(err)
			}
			requireNothingEnded(t, sweep)
			if sweep, err := newSandboxSweep(scope); err == nil {
				t.Error("a cleanup began without the session")
				requireNothingEnded(t, sweep)
			}
		})
	}
}

func requireNothingEnded(t *testing.T, sweep *sandboxSweep) {
	t.Helper()
	ended := map[int]bool{}
	sweep.signal = func(pid int, _ syscall.Signal) error { ended[pid] = true; return nil }
	if recognized, err := sweep.recognized(); recognized {
		t.Errorf("programs were recognized without the session: %v", err)
	}
	if _, err := sweep.run(context.Background()); !errors.Is(err, ErrSandboxCleanup) || len(ended) != 0 {
		t.Errorf("%d programs would have been ended: %v", len(ended), err)
	}
}

func TestTerminateSandboxedFollowsRespawningProcess(t *testing.T) {
	requireSandbox(t)
	scope, base := sandboxFixture(t)
	pipe, writer := holdPipe(t)
	script := filepath.Join(base, "respawn.sh")
	body := "#!/bin/sh\ni=${1:-0}\n[ \"$i\" -ge 400 ] && exit 0\n[ \"$i\" -eq 3 ] && echo respawned\n/bin/sleep 0.05\n(\"$0\" $((i+1)) &)\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	arguments := append(sessionSandbox(scope), "/bin/sh", "-c", "("+strconv.Quote(script)+" &)")
	command := exec.Command(arguments[0], arguments[1:]...)
	command.ExtraFiles = []*os.File{writer}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	line := make([]byte, len("respawned\n"))
	if _, err := io.ReadFull(output, line); err != nil || string(line) != "respawned\n" {
		t.Fatalf("the respawning process did not start: %q %v", line, err)
	}
	if _, err := TerminateSandboxed(context.Background(), scope); err != nil {
		t.Fatal(err)
	}
	if !pipe.released(time.Second) {
		t.Fatal("the respawning process continued")
	}
	_ = command.Wait()
}

func TestSandboxScopeRequiresExistingPaths(t *testing.T) {
	scope, base := sandboxFixture(t)
	t.Chdir(filepath.Dir(scope.Writable))
	other := locked(t, SandboxScope{Hidden: filepath.Join(base, "other.lock")})
	released := locked(t, SandboxScope{Hidden: filepath.Join(base, "released.lock")})
	if err := released.Lock.Release(); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]SandboxScope{
		"missing writable":  {Writable: filepath.Join(base, "absent"), Hidden: scope.Hidden, Lock: scope.Lock},
		"missing hidden":    {Writable: scope.Writable, Hidden: filepath.Join(base, "absent"), Lock: scope.Lock},
		"empty":             {},
		"relative writable": {Writable: filepath.Base(scope.Writable), Hidden: scope.Hidden, Lock: scope.Lock},
		"relative hidden":   {Writable: scope.Writable, Hidden: filepath.Base(scope.Hidden), Lock: scope.Lock},
		"no directory":      {Writable: scope.Hidden, Hidden: scope.Hidden, Lock: scope.Lock},
		"hidden directory":  {Writable: scope.Writable, Hidden: base, Lock: scope.Lock},
		"no lock":           {Writable: scope.Writable, Hidden: scope.Hidden},
		"another lock":      {Writable: scope.Writable, Hidden: scope.Hidden, Lock: other.Lock},
		"a released lock":   {Writable: scope.Writable, Hidden: released.Hidden, Lock: released.Lock},
	} {
		if _, err := TerminateSandboxed(context.Background(), bad); !errors.Is(err, ErrSandboxCleanup) {
			t.Errorf("%s accepted: %v", name, err)
		}
		if _, err := SandboxRecognized(bad); err == nil {
			t.Errorf("%s accepted by the check", name)
		}
	}
}

func closeWith(t *testing.T, path string, commands ...[]string) {
	t.Helper()
	t.Cleanup(func() {
		for _, command := range reopenWorkspace {
			_ = exec.Command(command[0], append(command[1:], path)...).Run()
		}
	})
	for _, command := range commands {
		if output, err := exec.Command(command[0], append(command[1:], path)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
}

func sweepFixture(processes ...runningProcess) *sandboxSweep {
	return &sandboxSweep{
		list: func() ([]runningProcess, error) { return processes, nil },
		find: func(pid int) (runningProcess, error) {
			for _, process := range processes {
				if process.pid == pid {
					return process, nil
				}
			}
			return runningProcess{}, syscall.ESRCH
		},
		owns:      func(runningProcess) (bool, error) { return true, nil },
		unchanged: func() error { return nil },
		signal:    func(int, syscall.Signal) error { return nil },
		limit:     50 * time.Millisecond,
		pause:     time.Millisecond,
	}
}

var (
	sweepTarget    = runningProcess{pid: 4000001, parent: 1, birth: 100}
	errUnavailable = errors.New("unavailable")
)

func TestSandboxSweepReportsProcessThatNeverExits(t *testing.T) {
	signals := 0
	sweep := sweepFixture(sweepTarget)
	sweep.signal = func(int, syscall.Signal) error { signals++; return nil }
	if _, err := sweep.run(context.Background()); !errors.Is(err, ErrSandboxCleanup) || signals == 0 {
		t.Fatalf("unkillable process reported clean: %v after %d signals", err, signals)
	}
}

func TestSandboxSweepWaitsForEveryProcessItSignaled(t *testing.T) {
	const passes = 5
	signals, looks := 0, 0
	sweep := sweepFixture(sweepTarget)
	sweep.limit = 10 * time.Second
	sweep.owns = func(runningProcess) (bool, error) { looks++; return looks == 1, nil }
	sweep.signal = func(int, syscall.Signal) error { signals++; return nil }
	sweep.find = func(int) (runningProcess, error) {
		if signals >= passes {
			return runningProcess{}, syscall.ESRCH
		}
		return sweepTarget, nil
	}
	if count, err := sweep.run(context.Background()); err != nil || count != 1 || signals != passes {
		t.Fatalf("a process that is still ending was taken for ended: count=%d signals=%d %v", count, signals, err)
	}
}

func TestSandboxSweepFindsAProgramThatWasMissedByTheFirstLook(t *testing.T) {
	looks, signaled := 0, false
	sweep := sweepFixture(sweepTarget)
	sweep.list = func() ([]runningProcess, error) {
		if looks++; looks == 1 || signaled {
			return nil, nil
		}
		return []runningProcess{sweepTarget}, nil
	}
	sweep.signal = func(int, syscall.Signal) error { signaled = true; return nil }
	sweep.find = func(int) (runningProcess, error) {
		if signaled {
			return runningProcess{}, syscall.ESRCH
		}
		return sweepTarget, nil
	}
	if count, err := sweep.run(context.Background()); err != nil || count != 1 {
		t.Fatalf("one empty look was taken for the end: count=%d %v", count, err)
	}
}

func TestSandboxSweepAcceptsAProgramThatEndsBeforeItsSignal(t *testing.T) {
	ended := false
	sweep := sweepFixture(sweepTarget)
	sweep.owns = func(runningProcess) (bool, error) { return !ended, nil }
	sweep.signal = func(int, syscall.Signal) error { ended = true; return syscall.ESRCH }
	sweep.find = func(int) (runningProcess, error) {
		if ended {
			return runningProcess{}, syscall.ESRCH
		}
		return sweepTarget, nil
	}
	if _, err := sweep.run(context.Background()); err != nil {
		t.Fatalf("a program that ended by itself was reported: %v", err)
	}
}

func TestSandboxSweepEndsNothingElseOnceTheSessionIsReplaced(t *testing.T) {
	second := sweepTarget
	second.pid++
	sweep, signals := sweepFixture(sweepTarget, second), 0
	sweep.signal = func(int, syscall.Signal) error { signals++; return nil }
	sweep.unchanged = func() error {
		if signals > 0 {
			return errUnavailable
		}
		return nil
	}
	if _, err := sweep.run(context.Background()); !errors.Is(err, ErrSandboxCleanup) || !errors.Is(err, errUnavailable) || signals != 1 {
		t.Fatalf("%d programs were ended in a session that was replaced after the first: %v", signals, err)
	}
}

func TestSandboxSweepNeverSignalsReplacedProcess(t *testing.T) {
	replaced := sweepTarget
	replaced.birth++
	sweep := sweepFixture(sweepTarget)
	sweep.find = func(int) (runningProcess, error) { return replaced, nil }
	sweep.signal = func(int, syscall.Signal) error { t.Fatal("signaled a replacement"); return nil }
	if count, err := sweep.run(context.Background()); err != nil || count != 0 {
		t.Fatalf("%d %v", count, err)
	}
}

func TestSandboxSweepFailuresAreReported(t *testing.T) {
	for name, change := range map[string]func(*sandboxSweep){
		"list": func(s *sandboxSweep) { s.list = func() ([]runningProcess, error) { return nil, errUnavailable } },
		"check": func(s *sandboxSweep) {
			s.owns = func(runningProcess) (bool, error) { return false, errUnavailable }
		},
		"signal": func(s *sandboxSweep) { s.signal = func(int, syscall.Signal) error { return errUnavailable } },
		"find": func(s *sandboxSweep) {
			s.find = func(int) (runningProcess, error) { return runningProcess{}, errUnavailable }
		},
		"session without programs": func(s *sandboxSweep) {
			s.list = func() ([]runningProcess, error) { return nil, nil }
			s.unchanged = func() error { return errUnavailable }
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweep := sweepFixture(sweepTarget)
			change(sweep)
			if _, err := sweep.run(context.Background()); !errors.Is(err, ErrSandboxCleanup) || !errors.Is(err, errUnavailable) {
				t.Fatalf("the failure was not reported with its cause: %v", err)
			}
		})
	}
}

func TestSandboxSweepIgnoresUnreadableProcessThatAlreadyExited(t *testing.T) {
	sweep := sweepFixture(sweepTarget)
	sweep.owns = func(runningProcess) (bool, error) { return false, errUnavailable }
	sweep.find = func(int) (runningProcess, error) { return runningProcess{}, syscall.ESRCH }
	if count, err := sweep.run(context.Background()); err != nil || count != 0 {
		t.Fatalf("%d %v", count, err)
	}
}

func TestSandboxSweepIgnoresItselfAndTheFirstProcess(t *testing.T) {
	sweep := sweepFixture(runningProcess{pid: 1, birth: 1}, runningProcess{pid: os.Getpid(), parent: 1, birth: 100})
	sweep.signal = func(int, syscall.Signal) error { t.Fatal("signaled"); return nil }
	if count, err := sweep.run(context.Background()); err != nil || count != 0 {
		t.Fatalf("%d %v", count, err)
	}
}

func TestSandboxSweepHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	looks := 0
	sweep := sweepFixture(sweepTarget)
	sweep.owns = func(runningProcess) (bool, error) { looks++; return true, nil }
	if _, err := sweep.run(ctx); !errors.Is(err, ErrSandboxCleanup) || !errors.Is(err, context.Canceled) || looks != 1 {
		t.Fatalf("a canceled sweep looked %d times: %v", looks, err)
	}
}
