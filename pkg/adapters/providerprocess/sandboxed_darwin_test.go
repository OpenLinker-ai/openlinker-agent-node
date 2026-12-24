package providerprocess

import (
	"bufio"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

var closedWorkspaces = map[string][][]string{
	"no permission":              {{"/bin/chmod", "000"}},
	"an access list":             {denyEverything},
	"no permission, immutable":   {{"/bin/chmod", "000"}, {"/usr/bin/chflags", "uchg"}},
	"no permission, access list": {{"/bin/chmod", "000"}, denyEverything},
}

var denyEverything = []string{"/bin/chmod", "+a", "everyone deny list,search,add_file,add_subdirectory,delete_child,readattr,writeattr,readextattr,writeextattr,readsecurity,writesecurity,chown,delete"}

var reopenWorkspace = [][]string{{"/usr/bin/chflags", "nouchg"}, {"/bin/chmod", "-N"}, {"/bin/chmod", "700"}}

func requireSandbox(*testing.T) {}

func seatbelt(rules string) []string {
	return []string{"/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)" + rules}
}

func sessionSandbox(scope SandboxScope) []string {
	return seatbelt(denied("file-read* file-write*", "literal", scope.Hidden))
}

func foreignSandboxes(_ *testing.T, scope SandboxScope) map[string][]string {
	return map[string][]string{
		"another session":                        seatbelt(denied("file-read-data file-write*", "subpath", filepath.Dir(scope.Writable))),
		"sandbox that may read the state":        seatbelt(""),
		"sandbox that may change the state":      seatbelt(denied("file-read*", "literal", scope.Hidden)),
		"sandbox that may not see the workspace": seatbelt(denied("file-read* file-write*", "literal", scope.Hidden) + denied("file-read-data", "subpath", scope.Writable)),
	}
}

func denied(operations, filter, path string) string {
	return "(deny " + operations + " (" + filter + " " + strconv.Quote(path) + "))"
}

func TestSandboxCheckUnavailableIsExplicit(t *testing.T) {
	scope, _ := sandboxFixture(t)
	previous := systemFunction
	t.Cleanup(func() { systemFunction = previous })
	systemFunction = func(string) uintptr { return 0 }
	if _, err := TerminateSandboxed(context.Background(), scope); !errors.Is(err, ErrSandboxCheckUnavailable) {
		t.Fatalf("missing system interface accepted: %v", err)
	}
	if _, err := SandboxRecognized(scope); !errors.Is(err, ErrSandboxCheckUnavailable) {
		t.Fatalf("the check accepted this computer: %v", err)
	}
}

func TestAProgramIsRecognizedAsSoonAsItEntersItsSandbox(t *testing.T) {
	scope, _ := sandboxFixture(t)
	membership, err := newSandboxMembership(scope)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("/bin/sh", append([]string{"-c", `echo waiting; read next; exec "$@"`, "sh"}, append(sessionSandbox(scope), "/bin/sh", "-c", "echo inside; read next")...)...)
	stdin, inputErr := command.StdinPipe()
	stdout, outputErr := command.StdoutPipe()
	if err := errors.Join(inputErr, outputErr, command.Start()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errors.Join(stdin.Close(), command.Wait()) }()
	lines := bufio.NewReader(stdout)
	for _, step := range []struct {
		line  string
		owned bool
	}{{"waiting\n", false}, {"inside\n", true}} {
		if line, err := lines.ReadString('\n'); err != nil || line != step.line {
			t.Fatalf("%q instead of %q: %v", line, step.line, err)
		}
		process, err := findProcess(command.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if owned, err := membership.owns(process); err != nil || owned != step.owned {
			t.Fatalf("%q: belongs to the session: %v %v", step.line, owned, err)
		}
		if _, err := stdin.Write([]byte("go\n")); err != nil {
			t.Fatal(err)
		}
	}
}
