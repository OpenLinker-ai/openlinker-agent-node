package providerprocess

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var (
	closedWorkspaces = map[string][][]string{"no permission": {{"/bin/chmod", "000"}}}
	reopenWorkspace  = [][]string{{"/bin/chmod", "700"}}
)

func requireSandbox(t *testing.T) {
	requireCommand(t, namespaces("--unshare-user", "--unshare-pid")...)
}

func requireCommand(t *testing.T, sandbox ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), startLimit)
	defer cancel()
	command := exec.CommandContext(ctx, sandbox[0], append(sandbox[1:], "/bin/true")...)
	ConfigureTree(command)
	if output, err := command.CombinedOutput(); err != nil {
		t.Skipf("bubblewrap cannot create this sandbox here: %v: %s", err, output)
	}
}

func namespaces(arguments ...string) []string {
	return append([]string{"bwrap", "--dev-bind", "/", "/"}, arguments...)
}

func mounted(path string, arguments ...string) []string {
	return namespaces(append([]string{"--bind", path, path}, arguments...)...)
}

func sessionSandbox(scope SandboxScope) []string {
	return mounted(scope.Writable, "--unshare-user", "--unshare-pid")
}

func foreignSandboxes(t *testing.T, scope SandboxScope) map[string][]string {
	t.Helper()
	similar := scope.Writable + "-copy"
	for _, directory := range []string{similar, scope.Writable + "/inside"} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return map[string][]string{
		"a session with a similar path":        mounted(similar, "--unshare-user", "--unshare-pid"),
		"a sandbox of a part of the workspace": mounted(scope.Writable+"/inside", "--unshare-user", "--unshare-pid"),
		"a sandbox with the whole computer":    namespaces("--unshare-user", "--unshare-pid"),
		"a sandbox without its own processes":  mounted(scope.Writable, "--unshare-user"),
	}
}

func TestTerminateSandboxedEndsProcessesThatHideTheirMounts(t *testing.T) {
	requireSandbox(t)
	scope, _ := sandboxFixture(t)
	hiding := append(sessionSandbox(scope), "--proc", "/proc", "bwrap", "--unshare-user", "--unshare-pid", "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib", "--dev", "/dev")
	if _, err := os.Stat("/lib64"); err == nil {
		hiding = append(hiding, "--symlink", "usr/lib64", "/lib64")
	}
	requireCommand(t, hiding...)
	hidden := startDetached(t, "/", hiding...)
	if _, err := TerminateSandboxed(context.Background(), scope); err != nil || !hidden.released(time.Second) {
		t.Fatalf("a process with other mounts is still running: %v", err)
	}
}

func replaceProcessFiles(t *testing.T, files map[string]string, failures map[string]error) {
	t.Helper()
	previous := readProcessFile
	t.Cleanup(func() { readProcessFile = previous })
	readProcessFile = func(path string) ([]byte, error) {
		if err, failing := failures[path]; failing {
			return nil, &fs.PathError{Op: "read", Path: path, Err: err}
		}
		if content, replaced := files[path]; replaced {
			return []byte(content), nil
		}
		return previous(path)
	}
}

func statusOf(owner int, numbers ...int) string {
	text := fmt.Sprintf("Name:\tagent\nState:\tS (sleeping)\nUid:\t%d\t%d\t%d\t%d\nNSpid:", owner, owner, owner, owner)
	for _, number := range numbers {
		text += "\t" + strconv.Itoa(number)
	}
	return text + "\nThreads:\t1\n"
}

func mountOf(path string) string {
	return "22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/root rw\n30 22 8:1 /somewhere " + path + " rw,nosuid,relatime master:3 - ext4 /dev/root rw\n"
}

func TestAProcessBelongsToASessionByOwnerNamespaceAndMount(t *testing.T) {
	scope, _ := sandboxFixture(t)
	membership, err := newSandboxMembership(scope)
	if err != nil {
		t.Fatal(err)
	}
	const status, mounts, thread = "/proc/4000001/status", "/proc/4000001/mountinfo", "/proc/4000001/task/4000002"
	own, workspace := os.Getuid(), mountOf(scope.Writable)
	for name, test := range map[string]struct {
		files    map[string]string
		failures map[string]error
		owned    bool
		first    bool
		failure  error
	}{
		"first process":          {files: map[string]string{status: statusOf(own, 4000001, 1), mounts: workspace}, owned: true, first: true},
		"later process":          {files: map[string]string{status: statusOf(own, 4000001, 7), mounts: workspace}, owned: true},
		"nested once more":       {files: map[string]string{status: statusOf(own, 4000001, 7, 1), mounts: workspace}, owned: true},
		"another account":        {files: map[string]string{status: statusOf(own+1, 4000001, 1), mounts: workspace}},
		"the namespace of Node":  {files: map[string]string{status: statusOf(own, 4000001), mounts: workspace}},
		"without the workspace":  {files: map[string]string{status: statusOf(own, 4000001, 1), mounts: mountOf(scope.Writable + "-copy")}},
		"below the workspace":    {files: map[string]string{status: statusOf(own, 4000001, 1), mounts: mountOf(scope.Writable + "/inside")}},
		"above the workspace":    {files: map[string]string{status: statusOf(own, 4000001, 1), mounts: mountOf(strings.TrimSuffix(scope.Writable, "/workspace"))}},
		"empty files":            {files: map[string]string{status: "", mounts: ""}},
		"already gone":           {failures: map[string]error{status: fs.ErrNotExist}},
		"gone while reading":     {files: map[string]string{status: statusOf(own, 4000001, 1)}, failures: map[string]error{mounts: syscall.ESRCH}},
		"left its namespaces":    {files: map[string]string{status: statusOf(own, 4000001, 1)}, failures: map[string]error{mounts: syscall.EINVAL}},
		"hidden status":          {failures: map[string]error{status: syscall.EACCES}},
		"hidden mounts":          {files: map[string]string{status: statusOf(own, 4000001, 1)}, failures: map[string]error{mounts: syscall.EPERM}},
		"status not readable":    {failures: map[string]error{status: syscall.EMFILE}, failure: syscall.EMFILE},
		"mounts not readable":    {files: map[string]string{status: statusOf(own, 4000001, 1)}, failures: map[string]error{mounts: syscall.ENOMEM}, failure: syscall.ENOMEM},
		"its first thread ended": {files: map[string]string{status: statusOf(own, 4000001, 5), thread + "/mountinfo": workspace}, failures: map[string]error{mounts: syscall.EINVAL}, owned: true},
	} {
		t.Run(name, func(t *testing.T) {
			previous := listThreads
			t.Cleanup(func() { listThreads = previous })
			listThreads = func(int) []string { return []string{"/proc/4000001/task/4000001", thread} }
			failures := map[string]error{"/proc/4000001/task/4000001/mountinfo": syscall.EINVAL, thread + "/mountinfo": syscall.EINVAL}
			if _, answers := test.files[thread+"/mountinfo"]; answers {
				delete(failures, thread+"/mountinfo")
			}
			for path, failure := range test.failures {
				failures[path] = failure
			}
			replaceProcessFiles(t, test.files, failures)
			owned, err := membership.owns(runningProcess{pid: 4000001})
			if owned != test.owned || !errors.Is(err, test.failure) || test.failure == nil && err != nil {
				t.Fatalf("owned %v, error %v", owned, err)
			}
			if first, _ := membership.recognizes(runningProcess{pid: 4000001}); first != test.first {
				t.Fatalf("first process of the namespace: %v", first)
			}
		})
	}
}

func TestMountPointsAreReadExactly(t *testing.T) {
	for path, line := range map[string]string{
		"/plain":            `30 22 8:1 / /plain rw - ext4 /dev/root rw`,
		"/with space":       `30 22 8:1 / /with\040space rw - ext4 /dev/root rw`,
		"/tab\tline\nslash": `30 22 8:1 / /tab\011line\012slash rw - ext4 /dev/root rw`,
		`/back\slash`:       `30 22 8:1 / /back\134slash rw - ext4 /dev/root rw`,
	} {
		if !mountsPath([]byte("22 1 8:1 / / rw - ext4 /dev/root rw\nshort line\n"+line+"\n"), path) {
			t.Errorf("%q was not found in %q", path, line)
		}
		if mountsPath([]byte(line), path+"x") || mountsPath([]byte(line), path[:len(path)-1]) {
			t.Errorf("a path similar to %q was found", path)
		}
	}
	if mountsPath([]byte("30 22 8:1 /workspace / rw - ext4 /workspace rw\n"), "/workspace") {
		t.Error("something other than the mount point was compared")
	}
}

func TestSessionsAreRefusedWhereTheyCannotBeToldApart(t *testing.T) {
	scope, _ := sandboxFixture(t)
	own := strconv.Itoa(os.Getpid())
	for name, test := range map[string]struct {
		files    map[string]string
		failures map[string]error
	}{
		"the workspace is a mount of Node":      {files: map[string]string{"/proc/self/mountinfo": mountOf(scope.Writable)}},
		"the process list of another namespace": {files: map[string]string{"/proc/self/status": statusOf(os.Getuid(), os.Getpid()+1, os.Getpid())}},
		"a kernel without namespace numbers":    {files: map[string]string{"/proc/self/status": "Name:\tagent\nPid:\t" + own + "\n"}},
		"no status":                             {failures: map[string]error{"/proc/self/status": fs.ErrNotExist}},
		"no mounts":                             {failures: map[string]error{"/proc/self/mountinfo": syscall.EACCES}},
	} {
		t.Run(name, func(t *testing.T) {
			replaceProcessFiles(t, test.files, test.failures)
			if _, err := TerminateSandboxed(context.Background(), scope); !errors.Is(err, ErrSandboxCheckUnavailable) {
				t.Fatalf("sessions were taken for distinguishable: %v", err)
			}
			if _, err := SandboxRecognized(scope); !errors.Is(err, ErrSandboxCheckUnavailable) {
				t.Fatalf("the check accepted this computer: %v", err)
			}
		})
	}
}
