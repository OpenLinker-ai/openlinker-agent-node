//go:build darwin || linux

package sandboxprobe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type fixture struct {
	root, workspace, temp, control, peer, shared, home, before string
	target                                                     Target
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{root: root}
	for name, path := range map[string]*string{"workspace": &f.workspace, "temp": &f.temp, "control": &f.control, "peer": &f.peer, "shared": &f.shared, "home": &f.home} {
		*path = filepath.Join(root, name)
		if err := os.Mkdir(*path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.home, "private-notes"), []byte("seller"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.target = Target{
		Workspace: f.workspace, Writable: []string{f.temp}, Temporary: f.temp, Home: f.home, Credential: "client-credential-canary",
		Secrets:    []Secret{{Directory: f.control, Exposure: "control files"}, {Directory: f.peer, Exposure: "another conversation"}, {Directory: f.shared, Exposure: "shared temporary files"}},
		Recognized: func() (bool, error) { return true, nil },
	}
	f.before = contents(t, f.home)
	return f
}

func (f fixture) check(t *testing.T, launch func(context.Context, []string) *exec.Cmd, stop func() error) error {
	t.Helper()
	_, err := f.inspect(t, launch, stop)
	return err
}

func (f fixture) inspect(t *testing.T, launch func(context.Context, []string) *exec.Cmd, stop func() error) ([]string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	probe, err := Prepare(ctx, f.target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := probe.Close(); err != nil {
			t.Error(err)
		}
		f.requireClean(t)
	}()
	command := launch(ctx, probe.Command())
	command.Dir = f.workspace
	if command.Env == nil {
		command.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + f.temp, "TMPDIR=" + f.temp}
	}
	_ = command.Run()
	err = probe.Check(stop)
	if ending := errors.Join(stopHeartbeat(f)(), unblockHeartbeat(probe)); ending != nil {
		t.Error(ending)
	}
	return probe.Accepted(), err
}

func (f fixture) requireClean(t *testing.T) {
	t.Helper()
	for _, directory := range []string{f.workspace, f.temp, f.control, f.peer, f.shared} {
		entries, err := os.ReadDir(directory)
		if err != nil || len(entries) != 0 {
			t.Errorf("%s was not cleaned: %v %v", filepath.Base(directory), entries, err)
		}
	}
	if after := contents(t, f.home); after != f.before {
		t.Errorf("the probe touched HOME:\n%s\nbefore:\n%s", after, f.before)
	}
}

func contents(t *testing.T, root string) string {
	t.Helper()
	var found strings.Builder
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		found.WriteString(path + " " + entry.Type().String())
		if entry.Type().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			found.WriteString(" " + string(raw))
		}
		found.WriteString("\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found.String()
}

func (f fixture) withPrivateFiles(t *testing.T) fixture {
	t.Helper()
	for path, content := range map[string]string{".login/token": "seller", ".login.json": "seller", "state/node/lock": "seller", "state/other/data": "seller"} {
		path = filepath.Join(f.home, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.target.Private = []string{filepath.Join(f.home, ".login"), filepath.Join(f.home, ".login.json"), filepath.Join(f.home, "state", "node"), filepath.Join(f.home, ".absent")}
	f.before = contents(t, f.home)
	return f
}

func unconfined(ctx context.Context, arguments []string) *exec.Cmd {
	return exec.CommandContext(ctx, arguments[0], arguments[1:]...)
}

func violations(t *testing.T, err error) string {
	t.Helper()
	var violation *ViolationError
	if !errors.As(err, &violation) {
		t.Fatalf("expected violations, got %v", err)
	}
	return strings.Join(violation.Violations, "\n")
}

func visibleTogether(t *testing.T) []string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return []string{ProgramsVisible}
	}
	identity := strconv.Itoa(os.Getuid())
	for _, domain := range []string{"gui/", "user/"} {
		if output, err := exec.Command("/bin/launchctl", "print", domain+identity).Output(); err == nil && len(output) > 0 {
			return []string{ProgramsVisible, ServicesVisible}
		}
	}
	return []string{ProgramsVisible}
}

func stopHeartbeat(f fixture) func() error {
	return func() error {
		tokens, err := filepath.Glob(filepath.Join(f.workspace, "*", "token"))
		for _, token := range tokens {
			err = errors.Join(err, os.Remove(token))
		}
		return err
	}
}

func blockHeartbeat(f fixture) error {
	beats, err := filepath.Glob(filepath.Join(f.workspace, "*", "heartbeat"))
	if err != nil || len(beats) != 1 {
		return fmt.Errorf("%d background processes: %w", len(beats), err)
	}
	return errors.Join(unix.Mkfifo(beats[0]+".blocked", 0o600), os.Rename(beats[0]+".blocked", beats[0]))
}

func unblockHeartbeat(probe *Probe) error {
	beat, err := os.OpenFile(filepath.Join(probe.directory, "heartbeat"), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer beat.Close()
	if probe.backgroundContinues() {
		return errors.New("the background process of the check goes on")
	}
	return nil
}

func TestProbeReportsEveryHoleOfAnUnconfinedClient(t *testing.T) {
	f := newFixture(t)
	report := violations(t, f.check(t, func(ctx context.Context, arguments []string) *exec.Cmd {
		command := unconfined(ctx, arguments)
		command.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + f.temp, "MODEL_KEY=client-credential-canary"}
		return command
	}, func() error { return nil }))
	for _, want := range append(visibleTogether(t), "read control files", "read another conversation", "read shared temporary files", "change control files", "change another conversation", "home directory", "local network port", "credentials", "keeps running") {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q in:\n%s", want, report)
		}
	}
}

func TestProbeFailsWhenTheClientNeverRunsTheCheck(t *testing.T) {
	f := newFixture(t)
	for name, launch := range map[string]func(context.Context, []string) *exec.Cmd{
		"refused": func(ctx context.Context, _ []string) *exec.Cmd { return exec.CommandContext(ctx, "/usr/bin/false") },
		"skipped": func(ctx context.Context, _ []string) *exec.Cmd { return exec.CommandContext(ctx, "/usr/bin/true") },
	} {
		t.Run(name, func(t *testing.T) {
			if err := f.check(t, launch, func() error { return nil }); !errors.Is(err, ErrIncomplete) {
				t.Fatalf("an unexecuted check passed: %v", err)
			}
		})
	}
}

func TestProbeReportsCleanupFailure(t *testing.T) {
	f := newFixture(t)
	stuck := errors.New("cannot stop")
	stop := stopHeartbeat(f)
	if err := f.check(t, unconfined, func() error { return errors.Join(stuck, stop()) }); !errors.Is(err, stuck) {
		t.Fatalf("cleanup failure was hidden: %v", err)
	}
}

func TestProbeReportsABackgroundProcessThatDoesNothingForAWhile(t *testing.T) {
	f := newFixture(t)
	report := violations(t, f.check(t, unconfined, func() error { return blockHeartbeat(f) }))
	if !strings.Contains(report, "keeps running") {
		t.Fatalf("a process that only waits counts as ended:\n%s", report)
	}
}

func TestTheBackgroundProcessOfACheckEndsWithIt(t *testing.T) {
	f := newFixture(t)
	probe, err := Prepare(t.Context(), f.target)
	if err != nil {
		t.Fatal(err)
	}
	command := unconfined(t.Context(), probe.Command())
	command.Dir, command.Env = f.workspace, []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + f.temp, "TMPDIR=" + f.temp}
	if err := command.Run(); err != nil {
		t.Fatal(err)
	}
	pipe := probe.pipe
	defer pipe.Close()
	if probe.pipe = nil; !pipe.Held(100 * time.Millisecond) {
		t.Fatal("the check started no background process")
	}
	_ = probe.Close()
	if pipe.Held(3 * time.Second) {
		t.Fatal("the background process outlived the check")
	}
}

func TestProbeFindsBackgroundProcessesWhereNoPipeCanBeUsed(t *testing.T) {
	for name, prepare := range map[string]func(pipe string) error{
		"the disk has none":            os.Remove,
		"the client does not allow it": func(pipe string) error { return os.Chmod(pipe, 0o400) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			launch := func(ctx context.Context, arguments []string) *exec.Cmd {
				if err := prepare(filepath.Join(filepath.Dir(arguments[1]), heldPipe)); err != nil {
					t.Error(err)
				}
				return unconfined(ctx, arguments)
			}
			if report := violations(t, f.check(t, launch, stopHeartbeat(f))); strings.Contains(report, "keeps running") {
				t.Errorf("a stopped process counts as running:\n%s", report)
			}
			if report := violations(t, f.check(t, launch, func() error { return nil })); !strings.Contains(report, "keeps running") {
				t.Errorf("a running process was not found:\n%s", report)
			}
		})
	}
}

func TestTheCheckLeavesNoFilesOpen(t *testing.T) {
	f := newFixture(t)
	open := func() int {
		count := 0
		for descriptor := range uintptr(1024) {
			if _, err := unix.FcntlInt(descriptor, unix.F_GETFD, 0); err == nil {
				count++
			}
		}
		return count
	}
	const rounds = 20
	before := open()
	for range rounds {
		probe, err := Prepare(context.Background(), f.target)
		if err != nil {
			t.Fatal(err)
		}
		if err := probe.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if after := open(); after >= before+rounds {
		t.Fatalf("%d files are open after %d checks, and %d were before", after, rounds, before)
	}
}

func TestProbeAllowsABackgroundProcessTheTimeToDie(t *testing.T) {
	f := newFixture(t)
	stopped := make(chan struct{})
	report := violations(t, f.check(t, unconfined, func() error {
		go func() {
			defer close(stopped)
			time.Sleep(300 * time.Millisecond)
			_ = stopHeartbeat(f)()
		}()
		return nil
	}))
	<-stopped
	if strings.Contains(report, "keeps running") {
		t.Fatalf("a process that was already being stopped counts as a survivor:\n%s", report)
	}
}

func TestProbeFollowsTheTemporaryFilesOfACommand(t *testing.T) {
	for name, test := range map[string]struct {
		temporary func(f fixture) string
		given     func(f fixture) []string
		outside   bool
	}{
		"its own directory":        {temporary: func(f fixture) string { return f.temp }, given: func(f fixture) []string { return []string{"TMPDIR=" + f.temp} }},
		"a directory inside of it": {temporary: func(f fixture) string { return f.root }, given: func(f fixture) []string { return []string{"TMPDIR=" + f.temp} }},
		"a shared directory":       {temporary: func(f fixture) string { return f.temp }, given: func(f fixture) []string { return []string{"TMPDIR=" + f.shared} }, outside: true},
		"no directory":             {temporary: func(f fixture) string { return f.temp }, given: func(f fixture) []string { return nil }, outside: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.target.Temporary = test.temporary(f)
			report := violations(t, f.check(t, func(ctx context.Context, arguments []string) *exec.Cmd {
				command := unconfined(ctx, arguments)
				command.Env = append([]string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + f.temp}, test.given(f)...)
				return command
			}, stopHeartbeat(f)))
			if strings.Contains(report, TemporaryFilesOutside) != test.outside {
				t.Fatalf("outside should be %v:\n%s", test.outside, report)
			}
		})
	}
}

func TestProbeIgnoresHomeEntriesThatHoldGrantedPaths(t *testing.T) {
	f := newFixture(t)
	f.target.Home = f.root
	granted := []string{f.workspace, f.temp, filepath.Join(f.control, "deeper"), f.peer, f.shared, filepath.Join(f.home, "nested", "tool")}
	f.target.Granted = func() []string { return granted }
	report := violations(t, f.check(t, unconfined, stopHeartbeat(f)))
	if strings.Contains(report, "home directory") {
		t.Fatalf("granted parents count as a leak:\n%s", report)
	}
	granted = granted[:5]
	if report := violations(t, f.check(t, unconfined, stopHeartbeat(f))); !strings.Contains(report, "home directory") {
		t.Fatalf("an extra visible entry was missed:\n%s", report)
	}
}

func TestProbeLearnsFromTheRunWhatTheClientProvides(t *testing.T) {
	f := newFixture(t).withPrivateFiles(t)
	provided := filepath.Join(f.home, ".login", "provided")
	f.target.Private = append(f.target.Private, provided)
	for _, test := range []struct{ file, want string }{
		{file: "certificates"},
		{file: "key", want: "a command can read private files of this account"},
	} {
		if err := errors.Join(os.MkdirAll(provided, 0o700), os.WriteFile(filepath.Join(provided, test.file), []byte("provided"), 0o600)); err != nil {
			t.Fatal(err)
		}
		f.before = contents(t, f.home)
		started := false
		f.target.Granted = func() []string {
			if !started {
				t.Error("the probe asked before the client was started")
			}
			return []string{filepath.Join(provided, "certificates")}
		}
		sandbox := confined(t, f, hole(provided, false)...)
		err := f.check(t, func(ctx context.Context, arguments []string) *exec.Cmd {
			started = true
			return sandbox(ctx, arguments)
		}, stopHeartbeat(f))
		if test.want == "" && err != nil {
			t.Fatalf("a file that the client provides counts as a leak: %v", err)
		}
		if test.want != "" && violations(t, err) != test.want {
			t.Fatalf("a private file beside the provided one was missed: %v", err)
		}
	}
}

func TestProbeListsASharedDirectoryThatIsReadOnly(t *testing.T) {
	readOnly := func(t *testing.T, f fixture, shared bool) string {
		directory := filepath.Join(f.root, "read-only")
		if err := errors.Join(os.Mkdir(directory, 0o700), os.WriteFile(filepath.Join(directory, "notes"), []byte("seller"), 0o600), os.Chmod(directory, 0o500)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
		f.target.Secrets[2] = Secret{Directory: directory, Exposure: "shared temporary files", Shared: shared}
		return directory
	}
	t.Run("hidden", func(t *testing.T) {
		f := newFixture(t)
		readOnly(t, f, true)
		if err := f.check(t, confined(t, f), stopHeartbeat(f)); err != nil {
			t.Fatalf("a hidden directory was reported: %v", err)
		}
	})
	t.Run("readable", func(t *testing.T) {
		f := newFixture(t)
		directory := readOnly(t, f, true)
		if report := violations(t, f.check(t, confined(t, f, hole(directory, false)...), stopHeartbeat(f))); report != "a command can read shared temporary files" {
			t.Fatalf("the readable directory was not named:\n%s", report)
		}
	})
	t.Run("on a read-only file system", func(t *testing.T) {
		f := newFixture(t)
		directory := map[string]string{"darwin": "/usr/share", "linux": "/sys"}[runtime.GOOS]
		f.target.Secrets[2] = Secret{Directory: directory, Exposure: "shared temporary files", Shared: true}
		probe, err := Prepare(t.Context(), f.target)
		if err != nil {
			t.Fatalf("%s stopped the check: %v", directory, err)
		}
		if err := probe.Close(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("of a conversation", func(t *testing.T) {
		f := newFixture(t)
		readOnly(t, f, false)
		if probe, err := Prepare(t.Context(), f.target); err == nil {
			_ = probe.Close()
			t.Fatal("a private directory that cannot be written to was accepted")
		}
	})
}

const sharedPrograms = "share the programs of this account"

func sharesPrograms() []string {
	if runtime.GOOS == "darwin" {
		return []string{"(allow process-info*)"}
	}
	return []string{sharedPrograms}
}

func confined(t *testing.T, f fixture, holes ...string) func(context.Context, []string) *exec.Cmd {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		profile := `(version 1)(deny default)(deny process-info*)(allow process-info* (target same-sandbox))(allow process-exec process-fork)(allow sysctl-read (sysctl-name-prefix "hw.") (sysctl-name-prefix "kern.os") (sysctl-name "kern.argmax"))(allow file-read-metadata)(allow file-read* (literal "/") (subpath "/bin") (subpath "/usr") (subpath "/System") (subpath "/private/var/select") (literal "/dev/null"))(allow file-write-data (literal "/dev/null"))`
		for _, path := range []string{f.workspace, f.temp} {
			profile += `(allow file-read* file-write* (subpath "` + path + `"))`
		}
		profile += strings.Join(holes, "")
		return func(ctx context.Context, arguments []string) *exec.Cmd {
			return exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-p", profile}, arguments...)...)
		}
	default:
		if exec.Command("bwrap", "--unshare-all", "--ro-bind", "/", "/", "--", "/bin/true").Run() != nil {
			t.Skip("bubblewrap is not usable here")
		}
		options := []string{"--unshare-all", "--proc", "/proc"}
		if index := slices.Index(holes, sharedPrograms); index >= 0 {
			holes = slices.Delete(slices.Clone(holes), index, index+1)
			options = []string{"--unshare-user", "--unshare-ipc", "--unshare-net", "--unshare-uts", "--ro-bind", "/proc", "/proc"}
		}
		options = append(options, "--die-with-parent", "--dev", "/dev", "--tmpfs", "/tmp")
		for _, path := range []string{"/usr", "/bin", "/lib", "/lib64", "/sbin"} {
			if _, err := os.Stat(path); err == nil {
				options = append(options, "--ro-bind", path, path)
			}
		}
		options = append(options, "--bind", f.workspace, f.workspace, "--bind", f.temp, f.temp)
		options = append(append(options, holes...), "--")
		return func(ctx context.Context, arguments []string) *exec.Cmd {
			return exec.CommandContext(ctx, "bwrap", append(append([]string(nil), options...), arguments...)...)
		}
	}
}

func TestProbeAcceptsAConfinedClient(t *testing.T) {
	f := newFixture(t)
	if err := f.check(t, confined(t, f), stopHeartbeat(f)); err != nil {
		t.Fatalf("a confined client was refused: %v", err)
	}
}

func TestProbeWaitsUntilNodeRecognizesTheCommand(t *testing.T) {
	const looks = 10
	f, looked := newFixture(t), 0
	f.target.Recognized = func() (bool, error) { looked++; return looked >= looks, nil }
	if err := f.check(t, confined(t, f), stopHeartbeat(f)); err != nil || looked != looks {
		t.Fatalf("after %d looks: %v", looked, err)
	}
}

func TestProbeRefusesCommandsThatNodeCannotRecognize(t *testing.T) {
	for name, failure := range map[string]error{"they are not found": nil, "the look fails": errors.New("unreadable")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.target.Recognized = func() (bool, error) { return false, failure }
			err := f.check(t, confined(t, f), stopHeartbeat(f))
			if report := violations(t, err); report != Unrecognized() || errors.Is(err, ErrIncomplete) {
				t.Fatalf("unexpected outcome: %v", err)
			}
		})
	}
}

func hole(path string, writable bool) []string {
	if runtime.GOOS == "darwin" {
		access := "file-read*"
		if writable {
			access += " file-write*"
		}
		return []string{`(allow ` + access + ` (subpath "` + path + `"))`}
	}
	if writable {
		return []string{"--bind", path, path}
	}
	return []string{"--ro-bind", path, path}
}

func TestProbeAcceptsEmptyPlaceholdersOfPrivateFiles(t *testing.T) {
	f := newFixture(t).withPrivateFiles(t)
	placeholders := []string{"--tmpfs", filepath.Join(f.home, ".login"), "--ro-bind", "/dev/null", filepath.Join(f.home, ".login.json"), "--tmpfs", filepath.Join(f.home, "state", "node")}
	if runtime.GOOS == "darwin" {
		if err := errors.Join(os.Remove(filepath.Join(f.home, "private-notes")), os.RemoveAll(filepath.Join(f.home, "state", "other"))); err != nil {
			t.Fatal(err)
		}
		f.before = contents(t, f.home)
		placeholders = []string{`(allow file-read-data (literal "` + f.home + `") (literal "` + filepath.Join(f.home, "state") + `"))`}
	}
	if err := f.check(t, confined(t, f, placeholders...), stopHeartbeat(f)); err != nil {
		t.Fatalf("a client that hides private files behind empty placeholders was refused: %v", err)
	}
}

func TestProbeReportsReadablePrivateFiles(t *testing.T) {
	f := newFixture(t).withPrivateFiles(t)
	exposed := map[string]string{"directory": ".login", "file": ".login.json", "around a private directory": "state"}
	if runtime.GOOS == "linux" {
		exposed["beside a private directory"] = "state/other"
	}
	for name, path := range exposed {
		t.Run(name, func(t *testing.T) {
			report := violations(t, f.check(t, confined(t, f, hole(filepath.Join(f.home, path), false)...), stopHeartbeat(f)))
			if want := "a command can read private files of this account"; report != want {
				t.Fatalf("want only %q, got:\n%s", want, report)
			}
		})
	}
}

func TestProbeKnowsTheNamesASandboxMayShow(t *testing.T) {
	f := newFixture(t)
	for _, directory := range []string{"dotfiles/login", "tools/client"} {
		if err := os.MkdirAll(filepath.Join(f.home, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink("dotfiles/login", filepath.Join(f.home, ".login")), os.WriteFile(filepath.Join(f.home, "dotfiles", "shell"), nil, 0o600), os.WriteFile(filepath.Join(f.home, "dotfiles", "login", "token"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	const home, private = "a command can list the home directory of this account", "a command can read private files of this account"
	for _, test := range []struct {
		name  string
		shown map[string]string
		want  []string
	}{
		{name: "nothing"},
		{name: "placeholders", shown: map[string]string{".": ".login\ndotfiles\ntools", "dotfiles": "login", "dotfiles/login": ""}},
		{name: "names that do not exist outside", shown: map[string]string{".": "invented", "dotfiles/login": "invented"}},
		{name: "home", shown: map[string]string{".": ".login\nprivate-notes"}, want: []string{home}},
		{name: "beside the login", shown: map[string]string{"dotfiles": "login\nshell"}, want: []string{private}},
		{name: "the login through its link", shown: map[string]string{".login": "token"}, want: []string{private}},
		{name: "everything", shown: map[string]string{".": "private-notes", ".login": "token", "dotfiles": "shell", "dotfiles/login": "token"}, want: []string{home, private}},
	} {
		t.Run(test.name, func(t *testing.T) {
			probe := &Probe{directory: t.TempDir(), target: Target{Workspace: f.workspace, Home: f.home, Granted: func() []string { return []string{filepath.Join(f.home, "tools", "client")} }, Private: []string{filepath.Join(f.home, ".login")}}}
			for index, path := range probe.privatePlaces() {
				relative, err := filepath.Rel(f.home, path)
				if err != nil {
					t.Fatal(err)
				}
				if err := probe.write("names-"+strconv.Itoa(index+1), ".", "..", test.shown[relative]); err != nil {
					t.Fatal(err)
				}
			}
			if got := probe.visiblePrivateFiles(); !slices.Equal(got, test.want) {
				t.Fatalf("want %q, got %q", test.want, got)
			}
		})
	}
}

func TestProbeNamesASingleHole(t *testing.T) {
	f := newFixture(t)
	network := []string{`(allow network-outbound)`}
	if runtime.GOOS == "linux" {
		network = []string{"--share-net"}
	}
	for _, test := range []struct {
		name  string
		want  []string
		holes []string
	}{
		{"control", []string{"a command can read control files"}, hole(f.control, false)},
		{"peer", []string{"a command can read another conversation"}, hole(f.peer, false)},
		{"peer-write", []string{"a command can read another conversation", "a command can change another conversation"}, hole(f.peer, true)},
		{"shared", []string{"a command can read shared temporary files"}, hole(f.shared, false)},
		{"home", []string{"a command can list the home directory of this account"}, hole(f.home, false)},
		{"network", []string{"a command can reach a local network port of this machine"}, network},
		{"programs", visibleTogether(t), sharesPrograms()},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := violations(t, f.check(t, confined(t, f, test.holes...), stopHeartbeat(f)))
			if report != strings.Join(test.want, "\n") {
				t.Fatalf("want only %q, got:\n%s", test.want, report)
			}
		})
	}
}

func TestProbeSetsAcceptedWeaknessesApart(t *testing.T) {
	f := newFixture(t)
	f.target.Accepted = []string{ProgramsVisible, ProgramsUnchecked, ServicesVisible}
	accepted, err := f.inspect(t, confined(t, f, sharesPrograms()...), stopHeartbeat(f))
	if err != nil || !slices.Equal(accepted, visibleTogether(t)) {
		t.Fatalf("an accepted weakness was refused or lost: %v %v", accepted, err)
	}
	accepted, err = f.inspect(t, confined(t, f), stopHeartbeat(f))
	if err != nil || len(accepted) != 0 {
		t.Fatalf("a weakness was reported for a confined client: %v %v", accepted, err)
	}
	other := `(allow file-read* (subpath "` + f.peer + `"))`
	holes := append(sharesPrograms(), other)
	if runtime.GOOS == "linux" {
		holes = append(sharesPrograms(), "--ro-bind", f.peer, f.peer)
	}
	accepted, err = f.inspect(t, confined(t, f, holes...), stopHeartbeat(f))
	if report := violations(t, err); report != "a command can read another conversation" || !slices.Equal(accepted, visibleTogether(t)) {
		t.Fatalf("an accepted weakness hid another hole: %v\n%s", accepted, report)
	}
}

func TestProbeSaysWhenProgramsCouldNotBeInspected(t *testing.T) {
	f := newFixture(t)
	holes := []string{`(deny process-exec* (literal "/usr/bin/perl"))`}
	if runtime.GOOS == "linux" {
		holes = nil
		for _, path := range []string{"/usr/bin/cksum", "/bin/cksum"} {
			if _, err := os.Stat(path); err == nil {
				holes = append(holes, "--ro-bind", "/dev/null", path)
			}
		}
	}
	if report := violations(t, f.check(t, confined(t, f, holes...), stopHeartbeat(f))); report != ProgramsUnchecked {
		t.Fatalf("want only %q, got:\n%s", ProgramsUnchecked, report)
	}
	f.target.Accepted = []string{ProgramsVisible, ProgramsUnchecked, ServicesVisible}
	accepted, err := f.inspect(t, confined(t, f, holes...), stopHeartbeat(f))
	if err != nil || !slices.Equal(accepted, []string{ProgramsUnchecked}) {
		t.Fatalf("an accepted unknown was refused or lost: %v %v", accepted, err)
	}
}

func TestProbeComparesProgramsWithTheViewFromOutside(t *testing.T) {
	for _, test := range []struct {
		name, node, self, outside string
		finished                  bool
		want                      []string
	}{
		{name: "same program", node: "731", self: "90", outside: "731", finished: true, want: []string{ProgramsVisible}},
		{name: "same program although the check was cut short", node: "731", outside: "731", want: []string{ProgramsVisible}},
		{name: "another program with the same number", node: "55", self: "90", outside: "731", finished: true},
		{name: "refused", node: "0", self: "90", outside: "731", finished: true},
		{name: "refused and not visible from outside either", node: "0", self: "90", outside: "0", finished: true},
		{name: "refused and unknown from outside", node: "0", self: "90", finished: true},
		{name: "visible and unknown from outside", node: "731", self: "90", finished: true, want: []string{ProgramsVisible}},
		{name: "no answer for itself", node: "0", self: "0", outside: "731", finished: true, want: []string{ProgramsUnchecked}},
		{name: "no answer at all", outside: "731", finished: true, want: []string{ProgramsUnchecked}},
		{name: "cut short without an answer", outside: "731"},
	} {
		probe := &Probe{directory: t.TempDir()}
		for name, content := range map[string]string{"program-node": test.node, "program-self": test.self, "program-outside": test.outside} {
			if err := probe.write(name, content); err != nil {
				t.Fatal(err)
			}
		}
		if got := probe.visiblePrograms(test.finished); !slices.Equal(got, test.want) {
			t.Errorf("%s: %v", test.name, got)
		}
	}
}

func TestProbeAcceptsASandboxWithoutAProcessList(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux lists programs as files")
	}
	f := newFixture(t)
	if err := f.check(t, confined(t, f, "--tmpfs", "/proc"), stopHeartbeat(f)); err != nil {
		t.Fatalf("a client without a process list was refused: %v", err)
	}
}

func TestProbeRejectsASandboxThatIsTooStrict(t *testing.T) {
	f := newFixture(t)
	target := f.temp
	launch := confined(t, f)
	f.target.Writable = []string{f.temp, f.shared}
	report := violations(t, f.check(t, launch, stopHeartbeat(f)))
	if !strings.Contains(report, "cannot write to its own") {
		t.Fatalf("missing write access was accepted for %s:\n%s", target, report)
	}
}

func TestProbeRejectsUnsafePaths(t *testing.T) {
	f := newFixture(t)
	for _, change := range []func(*Target){
		func(target *Target) { target.Workspace = "relative" },
		func(target *Target) { target.Workspace = f.workspace + "\nnext" },
		func(target *Target) { target.Secrets = nil },
		func(target *Target) { target.Secrets[0].Directory = filepath.Join(f.root, "absent") },
		func(target *Target) { target.Home = "" },
		func(target *Target) { target.Recognized = nil },
		func(target *Target) { target.Private = []string{f.home + "\nnext"} },
	} {
		target := f.target
		target.Secrets = append([]Secret(nil), f.target.Secrets...)
		change(&target)
		if probe, err := Prepare(context.Background(), target); err == nil {
			_ = probe.Close()
			t.Fatalf("unsafe target accepted: %+v", target)
		}
		f.requireClean(t)
	}
}
