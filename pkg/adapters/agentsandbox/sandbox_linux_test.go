package agentsandbox

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"golang.org/x/sys/unix"
)

func probeSystem(action string, arguments []string) int {
	switch action {
	case "inspect":
		raw, err := os.ReadFile("/proc/" + arguments[0] + "/environ")
		fmt.Println(string(raw), err)
	case "keyring":
		if _, _, errno := unix.Syscall(unix.SYS_KEYCTL, unix.KEYCTL_GET_KEYRING_ID, ^uintptr(2), 0); errno != 0 {
			fmt.Println("keyring", errno)
		} else {
			fmt.Println("keyring available")
		}
	case "syscalls":
		for _, call := range []struct {
			name   string
			number uintptr
		}{{"bpf", unix.SYS_BPF}, {"perf", unix.SYS_PERF_EVENT_OPEN}, {"uring", unix.SYS_IO_URING_SETUP}, {"userfaultfd", unix.SYS_USERFAULTFD}} {
			_, _, errno := unix.Syscall6(call.number, 0, 0, 0, 0, 0, 0)
			fmt.Println(call.name, errno == unix.EPERM)
		}
	default:
		return 2
	}
	return 0
}

func TestTheAgentHasItsOwnNamespaces(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	kinds := []string{"user", "net", "pid", "ipc", "uts", "mnt"}
	script := ""
	for _, kind := range kinds {
		script += "readlink /proc/self/ns/" + kind + "\n"
	}
	inside := strings.Fields(w.shell(script))
	if len(inside) != len(kinds) {
		t.Fatalf("%v", inside)
	}
	for index, kind := range kinds {
		if outside, err := os.Readlink("/proc/self/ns/" + kind); err != nil || outside == inside[index] {
			t.Errorf("the agent shares the %s namespace", kind)
		}
	}
	output := w.shell(`grep -E '^(NoNewPrivs|CapEff|CapPrm|CapAmb|Seccomp):' /proc/self/status | tr -d '\t '
unshare -U true 2>/dev/null && echo nested; ls /proc | grep -c '^[0-9]'; hostname 2>/dev/null || cat /proc/sys/kernel/hostname`)
	for _, wanted := range []string{"NoNewPrivs:1\n", "CapEff:0000000000000000\n", "CapPrm:0000000000000000\n", "CapAmb:0000000000000000\n", "Seccomp:2\n"} {
		if !strings.Contains(output, wanted) {
			t.Errorf("missing %s in %s", strings.TrimSpace(wanted), output)
		}
	}
	if strings.Contains(output, "nested") {
		t.Error("the agent could create another user namespace")
	}
	if name, err := os.Hostname(); err == nil && strings.Contains(output, name) {
		t.Error("the name of this computer is visible")
	}
}

func TestTheRootFileSystemIsMinimalAndReadOnly(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	output := w.shell(`for directory in / /etc /dev /usr /proc /proc/sys/kernel /root /home /run /sys /var; do (echo x > "$directory/openlinker-probe") 2>/dev/null && echo "wrote $directory"; done
ls -A / | tr '\n' ' '; echo; ls -A /etc | tr '\n' ' '; echo; cat /etc/passwd; ls /sys /run 2>/dev/null; ls -A /dev | tr '\n' ' '`)
	if strings.Contains(output, "wrote ") {
		t.Fatalf("system directories were writable: %s", output)
	}
	lines := strings.Split(output, "\n")
	for _, absent := range []string{"root", "sys", "run", "boot", "mnt", "media", "srv"} {
		if strings.Contains(" "+lines[0]+" ", " "+absent+" ") {
			t.Errorf("/%s is visible", absent)
		}
	}
	for _, absent := range []string{"shadow", "ssh", "hostname", "machine-id", "resolv.conf"} {
		if strings.Contains(" "+lines[1]+" ", " "+absent+" ") {
			t.Errorf("/etc/%s is visible", absent)
		}
	}
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, current.Username+":x:"+current.Uid+":"+current.Gid+"::"+w.sandbox.Home+":/bin/sh\n") || strings.Contains(output, "daemon:") {
		t.Fatalf("unexpected accounts: %s", output)
	}
	if output := w.shell("id -un; getent hosts localhost | head -1 | awk '{print $1}'"); !strings.HasPrefix(output, current.Username+"\n") {
		t.Fatal(output)
	}
}

func TestTemporaryDirectoriesBelongToTheSession(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	w.shell(`echo one > /tmp/one; echo two > /var/tmp/two; echo three > "$TMPDIR/three"; echo four > /dev/shm/four`)
	for name, want := range map[string]string{"one": "one\n", "two": "two\n", "three": "three\n", "shm/four": "four\n"} {
		if got := w.read(filepath.Join(w.sandbox.Temp, name)); got != want {
			t.Errorf("%s was not stored in the session directory", name)
		}
	}
}

func TestEverythingEndsWithTheAgent(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	w.serveModel()
	w.shell(`(setsid /bin/sh -c 'while :; do date +%s%N > beat; sleep 0.05; done' </dev/null >/dev/null 2>&1 &)
while [ ! -s beat ]; do sleep 0.05; done`)
	if !quiet(t, filepath.Join(w.sandbox.Workspace, "beat")) {
		t.Fatal("a detached process survived the agent")
	}
}

func processesNaming(t *testing.T, marker string) int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		if raw, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline")); err == nil && strings.Contains(string(raw), marker) {
			count++
		}
	}
	return count
}

func TestReleaseWaitsUntilTheSandboxIsEmpty(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	marker := "leftover-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	command, _, diagnostics := w.start("/bin/sh", "-c", `for i in $(seq 200); do (setsid /bin/sh -c 'echo x >> started; while :; do sleep 60; done' "$1" </dev/null >/dev/null 2>&1 &); done
until [ "$(wc -l < started)" -ge 200 ]; do sleep 0.02; done`, "sh", marker)
	if err := command.Wait(); err != nil {
		t.Fatal(err, diagnostics)
	}
	if err := w.release[command](); err != nil {
		t.Fatal(err)
	}
	if left := processesNaming(t, marker); left != 0 {
		t.Fatalf("%d processes were still running after the sandbox was released", left)
	}
}

func TestReleaseFollowsTheProcessNamedByTheLauncher(t *testing.T) {
	space := &namespace{}
	if err := space.watch(); err != nil {
		t.Fatal(err)
	}
	bystander := startBystander(t)
	if _, err := fmt.Fprintf(space.files[0], `{"child-pid": %d}`, bystander.Process.Pid); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	time.AfterFunc(300*time.Millisecond, func() { _ = bystander.Process.Kill() })
	if err := space.release(); err != nil || time.Since(started) < 250*time.Millisecond {
		t.Fatalf("release returned after %s while the sandbox was running: %v", time.Since(started), err)
	}
}

func TestReleaseReportsASandboxThatDoesNotEnd(t *testing.T) {
	bystander := startBystander(t)
	info := []byte(fmt.Sprintf(`{"child-pid": %d, "pid-namespace": 1}`, bystander.Process.Pid))
	started := time.Now()
	if err := awaitEnd(info, 200*time.Millisecond); !errors.Is(err, providerprocess.ErrSandboxCleanup) || time.Since(started) > 5*time.Second {
		t.Fatalf("a running sandbox was reported as ended: %v", err)
	}
	if err := bystander.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(info, 5*time.Second); err != nil {
		t.Fatalf("an ended but unreaped sandbox was reported as running: %v", err)
	}
	_ = bystander.Wait()
	for _, content := range [][]byte{info, nil, []byte("{}"), []byte("not json")} {
		if err := awaitEnd(content, 200*time.Millisecond); err != nil {
			t.Fatalf("%s: %v", content, err)
		}
	}
}

func TestReleaseWithoutAStartedCommandReturnsAtOnce(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	_, release, err := w.sandbox.Command(t.Context(), "/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := errors.Join(release(), release()); err != nil || time.Since(started) > 2*time.Second {
		t.Fatalf("release took %s: %v", time.Since(started), err)
	}
}

func TestSensitiveKernelInterfacesAreClosed(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	probe := w.grantProbe()
	if output := w.run(probe, probeArgument, "keyring"); output != "keyring operation not permitted\n" {
		t.Fatal(output)
	}
	if output := w.run(probe, probeArgument, "syscalls"); output != "bpf true\nperf true\nuring true\nuserfaultfd true\n" {
		t.Fatal(output)
	}
}

func TestTaskCountIncludesThreads(t *testing.T) {
	t.Parallel()
	count, err := ownTasks()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("/proc/" + strconv.Itoa(os.Getpid()) + "/task")
	if err != nil || count < len(entries) {
		t.Fatalf("%d tasks, but this process alone has %d", count, len(entries))
	}
}
