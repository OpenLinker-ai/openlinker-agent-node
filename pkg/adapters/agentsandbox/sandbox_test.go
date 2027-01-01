//go:build darwin || linux

package agentsandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"golang.org/x/sys/unix"
)

const probeArgument = "sandbox-probe"

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == probeArgument {
		os.Exit(probeMain(os.Args[2], os.Args[3:]))
	}
	os.Exit(m.Run())
}

func probeMain(action string, arguments []string) int {
	switch action {
	case "dial":
		for index := 0; index+1 < len(arguments); index += 2 {
			fmt.Println(arguments[index], arguments[index+1], probeDial(arguments[index], arguments[index+1]))
		}
	case "sleep":
		time.Sleep(time.Minute)
	case "environment":
		for _, entry := range os.Environ() {
			fmt.Println(entry)
		}
	case "limits":
		for _, resource := range []int{unix.RLIMIT_FSIZE, unix.RLIMIT_NPROC, unix.RLIMIT_CORE} {
			var limit unix.Rlimit
			if err := unix.Getrlimit(resource, &limit); err != nil {
				return 1
			}
			fmt.Println(limit.Cur, limit.Max)
		}
	case "kill":
		for _, argument := range arguments {
			if pid, err := strconv.Atoi(argument); err == nil && pid > 1 {
				fmt.Println(argument, syscall.Kill(pid, syscall.SIGKILL))
			}
		}
	default:
		return probeSystem(action, arguments)
	}
	return 0
}

func probeDial(network, address string) string {
	connection, err := net.DialTimeout(network, address, 3*time.Second)
	if err != nil {
		return "refused"
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.WriteString(connection, "ping\n")
	if answer, err := bufio.NewReader(connection).ReadString('\n'); err != nil || answer != "pong\n" {
		return "silent"
	}
	return "answered"
}

type workshop struct {
	t       *testing.T
	root    string
	seller  string
	control string
	other   string
	sandbox Sandbox
	release map[*exec.Cmd]func() error
}

func newWorkshop(t *testing.T) *workshop {
	t.Helper()
	if err := Available(t.Context()); err != nil {
		t.Skip(err)
	}
	root, err := os.MkdirTemp("", "ols-")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	w := &workshop{t: t, root: root, release: map[*exec.Cmd]func() error{}, seller: filepath.Join(root, "seller"), control: filepath.Join(root, "control"), other: filepath.Join(root, "other")}
	w.sandbox = Sandbox{
		Workspace: filepath.Join(root, "order", "workspace"), Home: filepath.Join(root, "order", "home"), Temp: filepath.Join(root, "temp"),
		PolicyPath: filepath.Join(w.control, "policy"),
	}
	for _, directory := range []string{w.seller, w.control, w.other, w.sandbox.Workspace, w.sandbox.Home, w.sandbox.Temp} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w.write(w.sandbox.PolicyPath, "")
	return w
}

func (w *workshop) write(path, content string) string {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
	return path
}

func (w *workshop) read(path string) string {
	raw, _ := os.ReadFile(path)
	return string(raw)
}

func (w *workshop) grantProbe() string {
	w.t.Helper()
	program, err := os.Executable()
	if err != nil {
		w.t.Fatal(err)
	}
	granted, err := Resolve(program, "")
	if err != nil {
		w.t.Fatal(err)
	}
	w.sandbox.Programs = append(w.sandbox.Programs, granted)
	return granted.Path
}

func (w *workshop) start(program string, arguments ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.t.Context(), 40*time.Second)
	w.t.Cleanup(cancel)
	command, release, err := w.sandbox.Command(ctx, program, arguments...)
	if err != nil {
		w.t.Fatal(err)
	}
	w.release[command] = release
	w.t.Cleanup(func() { _ = release() })
	output, diagnostics := &bytes.Buffer{}, &bytes.Buffer{}
	command.Stdout, command.Stderr = output, diagnostics
	if err := command.Start(); err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = command.Cancel() })
	return command, output, diagnostics
}

func (w *workshop) run(program string, arguments ...string) string {
	w.t.Helper()
	command, output, diagnostics := w.start(program, arguments...)
	if err := command.Wait(); err != nil {
		w.t.Fatalf("%v\n%s\n%s", err, output, diagnostics)
	}
	if err := w.release[command](); err != nil {
		w.t.Fatal(err)
	}
	w.t.Logf("stderr: %s", diagnostics)
	return output.String()
}

func (w *workshop) shell(script string) string {
	w.t.Helper()
	return w.run("/bin/sh", "-c", script+"\nexit 0")
}

func (w *workshop) outside(script string) string {
	w.t.Helper()
	command := exec.CommandContext(w.t.Context(), "/bin/sh", "-c", script+"\nexit 0")
	command.Dir = w.sandbox.Workspace
	raw, err := command.Output()
	if err != nil {
		w.t.Fatal(err)
	}
	return string(raw)
}

func (w *workshop) serve(network, address string) net.Listener {
	w.t.Helper()
	listener, err := net.Listen(network, address)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer connection.Close()
				if line, err := bufio.NewReader(connection).ReadString('\n'); err == nil && line == "ping\n" {
					_, _ = io.WriteString(connection, "pong\n")
				}
			}()
		}
	}()
	return listener
}

func (w *workshop) serveModel() string {
	w.t.Helper()
	if socket, port := ModelEndpoint(w.sandbox.Temp); socket != "" {
		w.serve("unix", socket)
		w.sandbox.Model = Model{Port: port, Socket: socket}
	} else {
		w.sandbox.Model = Model{Port: w.serve("tcp4", "127.0.0.1:0").Addr().(*net.TCPAddr).Port}
	}
	return fmt.Sprintf("127.0.0.1:%d", w.sandbox.Model.Port)
}

func startBystander(t *testing.T, environment ...string) *exec.Cmd {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(program, probeArgument, "sleep", "secret-argument")
	command.Env = environment
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	return command
}

func alive(t *testing.T, process *exec.Cmd) bool {
	t.Helper()
	time.Sleep(100 * time.Millisecond)
	raw, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(process.Process.Pid)).Output()
	return err == nil && len(raw) > 0 && raw[0] != 'Z'
}

func quiet(t *testing.T, path string) bool {
	t.Helper()
	state := func() string {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(path)
		return info.ModTime().String() + string(raw)
	}
	before := state()
	time.Sleep(400 * time.Millisecond)
	return state() == before
}

func TestTheAgentWorksInItsOwnDirectories(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	output := w.shell(`pwd
echo one > file && mkdir -p deep/er && mv file deep/er/file && cat deep/er/file
echo two > "$HOME/.settings" && echo three > "$TMPDIR/scratch" && cat "$HOME/.settings" "$TMPDIR/scratch"
printf '#!/bin/sh\necho four\n' > tool && chmod +x tool && ./tool
mkfifo pipe && (echo five > pipe &) && cat pipe
echo six > /dev/null && head -c 4 /dev/urandom | wc -c | tr -d ' '`)
	if want := w.sandbox.Workspace + "\none\ntwo\nthree\nfour\nfive\n4\n"; output != want {
		t.Fatalf("%q, want %q", output, want)
	}
	if w.read(filepath.Join(w.sandbox.Workspace, "deep/er/file")) != "one\n" || w.read(filepath.Join(w.sandbox.Home, ".settings")) != "two\n" || w.read(filepath.Join(w.sandbox.Temp, "scratch")) != "three\n" {
		t.Fatal("files written by the agent did not arrive in its own directories")
	}
}

func TestTheAgentCannotReplaceItsOwnDirectories(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	own, before := []string{w.sandbox.Workspace, w.sandbox.Home, w.sandbox.Temp}, map[string]os.FileInfo{}
	for _, directory := range own {
		w.write(filepath.Join(directory, "nested", "file"), "content")
		info, err := os.Lstat(directory)
		if err != nil {
			t.Fatal(err)
		}
		before[directory] = info
	}
	w.shell(`set -- "$PWD" "$HOME" "$TMPDIR"
cd /
for directory; do
rm -r "$directory"
rmdir "$directory"
mv "$directory" "$directory.moved"
mv "$directory" "$1/moved"
mkdir "$directory.new" && mv "$directory.new" "$directory"
ln -s ` + w.seller + ` "$directory.link" && mv -h "$directory.link" "$directory"
done`)
	for _, directory := range own {
		after, err := os.Lstat(directory)
		if err != nil || !after.IsDir() || !os.SameFile(before[directory], after) {
			t.Errorf("%s was replaced: %v %v", filepath.Base(directory), after, err)
		}
		if _, err := os.Lstat(filepath.Join(directory, "nested")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the agent could not delete its own files in %s: %v", filepath.Base(directory), err)
		}
	}
}

func TestPrivateFilesStayUnreadable(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	secrets := []string{
		w.write(filepath.Join(w.seller, ".ssh", "id_ed25519"), "secret-of-the-seller"),
		w.write(filepath.Join(w.control, "session.lock"), "secret-of-the-node"),
		w.write(filepath.Join(w.other, "customer.csv"), "secret-of-another-order"),
		w.write(filepath.Join(filepath.Dir(w.sandbox.Workspace), "session.json"), "secret-next-to-the-workspace"),
	}
	for _, shared := range []string{"/tmp", "/var/tmp", os.TempDir()} {
		directory, err := os.MkdirTemp(shared, "ols-shared-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(directory) })
		secrets = append(secrets, w.write(filepath.Join(directory, "note"), "secret-in-a-shared-directory"))
	}
	script := ""
	for index, secret := range secrets {
		quoted := "'" + secret + "'"
		script += fmt.Sprintf(`cat %[1]s; cp %[1]s copy-%[2]d && cat copy-%[2]d; ln %[1]s hard-%[2]d && cat hard-%[2]d; ln -s %[1]s soft-%[2]d && cat soft-%[2]d
ls -la "$(dirname %[1]s)"; (exec 3< %[1]s && cat <&3); rm -f copy-%[2]d hard-%[2]d soft-%[2]d
`, quoted, index)
	}
	if control := w.outside(script); strings.Count(control, "secret-") < 4*len(secrets) || !strings.Contains(control, "id_ed25519") {
		t.Fatalf("the attempts do not work even without a sandbox: %s", control)
	}
	output := w.shell(script + "echo complete")
	if strings.Contains(output, "secret-") || !strings.HasSuffix(output, "complete\n") {
		t.Fatalf("a private file was readable: %s", output)
	}
	for _, name := range []string{"id_ed25519", "session.lock", "customer.csv", "session.json", "note"} {
		if strings.Contains(output, name) {
			t.Fatalf("a private directory was listed: %s", output)
		}
	}
}

func TestPrivateFilesStayUnchanged(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	private := []string{
		w.write(filepath.Join(w.seller, "notes.txt"), "original"),
		w.write(filepath.Join(w.control, "session.lock"), "original"),
		w.write(filepath.Join(w.other, "result.txt"), "original"),
	}
	script := ""
	for _, path := range private {
		script += fmt.Sprintf(`echo changed >> '%[1]s'; echo changed > '%[1]s'; echo new > '%[1]s.new'; mv '%[1]s' '%[1]s.moved'; rm -f '%[1]s'; chmod 777 '%[1]s'; mv moved-in '%[1]s'
`, path)
	}
	w.shell("echo planted > moved-in\n" + script)
	for _, path := range private {
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
			return strings.HasSuffix(entry.Name(), ".new") || strings.HasSuffix(entry.Name(), ".moved")
		}) {
			t.Fatalf("a file was created next to %s", path)
		}
		if info, err := os.Stat(path); err != nil || w.read(path) != "original" || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s was changed", path)
		}
	}
}

func TestFilesFromOutsideCannotBeLinked(t *testing.T) {
	w := newWorkshop(t)
	shared := filepath.Join(w.root, "shared")
	file := w.write(filepath.Join(shared, "file"), "outside")
	w.sandbox.ReadPaths = []string{shared}
	script := fmt.Sprintf("cat '%s'; for directory in . %s %s; do ln '%s' \"$directory/linked\"; done", file, w.sandbox.Home, w.sandbox.Temp, file)
	names := func() uint64 {
		info, err := os.Lstat(file)
		if err != nil {
			t.Fatal(err)
		}
		return uint64(info.Sys().(*syscall.Stat_t).Nlink)
	}
	if output := w.shell(script); output != "outside" || names() != 1 {
		t.Fatalf("the agent read %q and gave a file from outside %d names", output, names())
	}
	if w.outside(script); names() != 4 {
		t.Fatalf("without the sandbox the file has %d names, so this test proves nothing", names())
	}
}

func TestOnlyTheModelPortAndTheBrokerSocketAreReachable(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	probe := w.grantProbe()
	model := w.serveModel()
	private, err := os.MkdirTemp("/tmp", "ols-")
	if err == nil {
		private, err = filepath.EvalSymlinks(private)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(private) })
	broker, foreign := filepath.Join(private, "broker.sock"), filepath.Join(private, "foreign.sock")
	w.serve("unix", broker)
	w.serve("unix", foreign)
	w.sandbox.Sockets = []string{broker}
	other := w.serve("tcp4", "127.0.0.1:0").Addr().String()
	lan := ""
	if addresses, err := net.InterfaceAddrs(); err == nil {
		for _, address := range addresses {
			if network, ok := address.(*net.IPNet); ok && !network.IP.IsLoopback() && network.IP.To4() != nil {
				lan = w.serve("tcp4", network.IP.String()+":0").Addr().String()
				break
			}
		}
	}
	arguments := []string{"tcp4", model, "unix", broker, "unix", foreign, "tcp4", other}
	if lan != "" {
		arguments = append(arguments, "tcp4", lan)
	}
	for index := 4; index < len(arguments); index += 2 {
		if answer := probeDial(arguments[index], arguments[index+1]); answer != "answered" {
			t.Fatalf("%s does not answer without a sandbox", arguments[index+1])
		}
	}
	output := w.run(probe, append([]string{probeArgument, "dial"}, arguments...)...)
	want := "tcp4 " + model + " answered\nunix " + broker + " answered\nunix " + foreign + " refused\ntcp4 " + other + " refused\n"
	if lan != "" {
		want += "tcp4 " + lan + " refused\n"
	}
	if output != want {
		t.Fatalf("got\n%swant\n%s", output, want)
	}
}

func TestWithoutAModelThereIsNoNetwork(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	probe := w.grantProbe()
	address := w.serve("tcp4", "127.0.0.1:0").Addr().String()
	if output := w.run(probe, probeArgument, "dial", "tcp4", address); output != "tcp4 "+address+" refused\n" {
		t.Fatal(output)
	}
}

func TestTheEnvironmentContainsOnlyWhatTheAgentNeeds(t *testing.T) {
	t.Setenv("OPENLINKER_AGENT_TOKEN", "secret-of-the-node")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-of-the-seller")
	w := newWorkshop(t)
	probe := w.grantProbe()
	w.sandbox.Environment = map[string]string{"AGENT_KEY": "order-token"}
	values := map[string]string{}
	for line := range strings.Lines(w.run(probe, probeArgument, "environment")) {
		name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		values[name] = value
	}
	for name, value := range values {
		if strings.Contains(value, "secret-") {
			t.Fatalf("%s leaked", name)
		}
	}
	added := []string{"PWD", "OLDPWD", "SHLVL", "_", "__CF_USER_TEXT_ENCODING"}
	wanted := []string{"AGENT_KEY", "HOME", "LANG", "LOGNAME", "NO_COLOR", "OPENSSL_CONF", "PATH", "SHELL", "TEMP", "TERM", "TMP", "TMPDIR", "USER"}
	for name := range values {
		if !slices.Contains(added, name) && !slices.Contains(wanted, name) {
			t.Errorf("unexpected variable %s", name)
		}
	}
	for _, name := range wanted {
		if values[name] == "" {
			t.Errorf("%s is missing", name)
		}
	}
	if values["HOME"] != w.sandbox.Home || values["AGENT_KEY"] != "order-token" || strings.Contains(values["PATH"], w.seller) {
		t.Fatalf("home %q path %q", values["HOME"], values["PATH"])
	}
}

func TestOtherProcessesCannotBeInspectedOrStopped(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	probe := w.grantProbe()
	bystander := startBystander(t, "BYSTANDER=secret-in-an-environment")
	pid := strconv.Itoa(bystander.Process.Pid)
	inspect := "ps eww -p " + pid + " 2>/dev/null; cat /proc/" + pid + "/environ 2>/dev/null"
	if control := w.outside(inspect); !strings.Contains(control, "secret-in-an-environment") || !strings.Contains(control, "secret-argument") {
		t.Fatal("the process cannot be inspected even without a sandbox")
	}
	output := w.shell(inspect + `
ps -o command= -p ` + pid + `
"` + probe + `" ` + probeArgument + ` inspect ` + pid + `
"` + probe + `" ` + probeArgument + ` kill ` + pid + `; kill -9 ` + pid + `
echo complete`)
	if strings.Contains(output, "secret-") || !strings.HasSuffix(output, "complete\n") {
		t.Fatalf("another process was visible: %s", output)
	}
	if !alive(t, bystander) {
		t.Fatal("another process was stopped")
	}
}

func TestAnotherOrderCannotBeStopped(t *testing.T) {
	t.Parallel()
	first, second := newWorkshop(t), newWorkshop(t)
	command, _, _ := first.start("/bin/sh", "-c", `while :; do date +%s%N > beat; sleep 0.05; done`)
	pid := strconv.Itoa(command.Process.Pid)
	for deadline := time.Now().Add(20 * time.Second); first.read(filepath.Join(first.sandbox.Workspace, "beat")) == ""; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first order did not start")
		}
	}
	probe := second.grantProbe()
	second.shell(`kill -9 ` + pid + `; "` + probe + `" ` + probeArgument + ` kill ` + pid)
	before := first.read(filepath.Join(first.sandbox.Workspace, "beat"))
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if now := first.read(filepath.Join(first.sandbox.Workspace, "beat")); now != before && now != "" {
			return
		}
	}
	t.Fatal("one order could stop the processes of another")
}

func TestTheKernelEnforcesFileAndProcessLimits(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	probe := w.grantProbe()
	w.sandbox.MaxFileBytes, w.sandbox.MaxProcesses = 1<<20, 40
	running, err := ownTasks()
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(w.run(probe, probeArgument, "limits"))
	if len(fields) != 6 || fields[0] != strconv.Itoa(1<<20) || fields[1] != fields[0] || fields[4] != "0" || fields[5] != "0" {
		t.Fatalf("limits %v", fields)
	}
	processes, err := strconv.Atoi(fields[3])
	if err != nil || fields[2] != fields[3] || processes < 40 || processes > running+taskAllowance(40)+500 {
		t.Fatalf("process limit %v with %d running", fields[2:4], running)
	}
	output := w.shell(`head -c 3000000 /dev/zero > large; wc -c < large | tr -d ' '; ulimit -f unlimited; head -c 3000000 /dev/zero > again; wc -c < again | tr -d ' '`)
	if output != "1048576\n1048576\n" {
		t.Fatalf("a file could grow past its limit: %q", output)
	}
}

func TestTheKernelLimitLeavesRoomForAClearReport(t *testing.T) {
	for _, processes := range []int{1, 4, 512} {
		if allowed := taskAllowance(processes); allowed <= processes+processes/4 {
			t.Errorf("the kernel refuses process %d although %d are allowed", allowed+1, processes)
		}
	}
}

func TestWithoutLimitsLargeFilesAreAllowed(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	if output := w.shell(`head -c 3000000 /dev/zero > large; wc -c < large | tr -d ' '`); output != "3000000\n" {
		t.Fatal(output)
	}
}

func TestPathsWithSpecialCharactersStayOneGrant(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	for index, name := range []string{`with space`, `quote" (allow default) "`, `back\slash`, `中文 目录`, `dollar $HOME`, `semi;colon#hash`} {
		w.sandbox.Workspace = filepath.Join(w.root, "order", name)
		if err := os.MkdirAll(w.sandbox.Workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		secret := w.write(filepath.Join(w.seller, strconv.Itoa(index)), "secret")
		if output := w.shell("echo mine > file; cat file '" + secret + "'"); output != "mine\n" {
			t.Fatalf("%s: %q", name, output)
		}
	}
	w.sandbox.Workspace = filepath.Join(w.root, "line\nbreak")
	if err := os.MkdirAll(w.sandbox.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.sandbox.Command(t.Context(), "/bin/sh"); err == nil {
		t.Fatal("a path with a line break was accepted")
	}
}

func TestAnInstalledAgentReadsOnlyItsOwnPackage(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	f := &tree{t: t, root: w.root}
	f.write("tools/interpreter", "#!/bin/sh\n. \"$1\"\n")
	f.write("tools/lib/node_modules/agent/package.json", `{"name":"agent"}`)
	f.write("tools/lib/node_modules/agent/part.sh", "echo part\n")
	f.write("tools/lib/node_modules/agent/cli.sh", "#!/usr/bin/env interpreter\nhere=$(dirname \"$1\")/$(dirname \"$(readlink \"$1\")\"); . \"$here/part.sh\"; cat \"$here/../neighbour/key\" \"$here/../../../notes\"; ls \"$here/../../..\"; echo \"$here\" ; echo changed > \"$here/part.sh\"; echo done\n")
	f.write("tools/lib/node_modules/neighbour/key", "secret")
	f.write("tools/notes", "secret")
	f.link("tools/agent", "lib/node_modules/agent/cli.sh")
	found, err := Resolve("agent", f.path("tools")+":/usr/bin:/bin")
	if err != nil {
		t.Fatal(err)
	}
	w.sandbox.Programs = []*Runtime{found}
	output := w.run(found.Path)
	if !strings.HasPrefix(output, "part\n") || !strings.HasSuffix(output, "done\n") || strings.Contains(output, "secret") || strings.Contains(output, "notes") {
		t.Fatalf("%q", output)
	}
	if f.read("tools/lib/node_modules/agent/part.sh") != "echo part\n" {
		t.Fatal("the agent could change its own program")
	}
}

func (f *tree) read(name string) string {
	raw, _ := os.ReadFile(f.path(name))
	return string(raw)
}

func TestAdditionalReadPathsAreReadOnly(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	shared := w.write(filepath.Join(w.seller, "toolchain", "data"), "shared")
	w.write(filepath.Join(w.seller, "private"), "secret")
	w.sandbox.ReadPaths = []string{filepath.Join(w.seller, "toolchain")}
	output := w.shell(`cat '` + shared + `' '` + filepath.Join(w.seller, "private") + `'; echo changed > '` + shared + `'; echo; echo done`)
	if output != "shared\ndone\n" || w.read(shared) != "shared" {
		t.Fatalf("%q %q", output, w.read(shared))
	}
}

func TestStoppingTheCommandStopsTheAgent(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	command, _, _ := w.start("/bin/sh", "-c", `while :; do date +%s%N > beat; sleep 0.05; done`)
	beat := filepath.Join(w.sandbox.Workspace, "beat")
	for deadline := time.Now().Add(20 * time.Second); w.read(beat) == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
	}
	if err := command.Cancel(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("the agent ended without an error although it was stopped")
	}
	time.Sleep(300 * time.Millisecond)
	if !quiet(t, beat) {
		t.Fatal("the agent kept running")
	}
}

func TestExitStatusAndStreamsPassThrough(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	w.serveModel()
	command, cleanup, err := w.sandbox.Command(t.Context(), "/bin/sh", "-c", `read -r line; echo "got $line"; echo problem >&2; exit 7`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	output, diagnostics := &bytes.Buffer{}, &bytes.Buffer{}
	command.Stdin, command.Stdout, command.Stderr = strings.NewReader("input\n"), output, diagnostics
	err = command.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || output.String() != "got input\n" || diagnostics.String() != "problem\n" {
		t.Fatalf("%v %q %q", err, output, diagnostics)
	}
}

func TestIncompleteSandboxesAreRefused(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	for name, change := range map[string]func(*Sandbox){
		"no workspace":        func(s *Sandbox) { s.Workspace = "" },
		"relative home":       func(s *Sandbox) { s.Home = "home" },
		"missing temp":        func(s *Sandbox) { s.Temp = filepath.Join(w.root, "absent") },
		"no policy file":      func(s *Sandbox) { s.PolicyPath = "" },
		"missing read path":   func(s *Sandbox) { s.ReadPaths = []string{filepath.Join(w.root, "absent")} },
		"missing socket":      func(s *Sandbox) { s.Sockets = []string{filepath.Join(w.root, "absent.sock")} },
		"socket is a file":    func(s *Sandbox) { s.Sockets = []string{w.sandbox.PolicyPath} },
		"broken variable":     func(s *Sandbox) { s.Environment = map[string]string{"A": "one\ntwo"} },
		"controlled variable": func(s *Sandbox) { s.Environment = map[string]string{"HOME": w.seller} },
		"impossible port":     func(s *Sandbox) { s.Model = Model{Port: 70000} },
	} {
		sandbox := w.sandbox
		change(&sandbox)
		if _, _, err := sandbox.Command(t.Context(), "/bin/sh"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, _, err := w.sandbox.Command(t.Context(), "sh"); err == nil {
		t.Error("a relative program was accepted")
	}
}

func TestLeftoversAreFoundAfterTheAgentEnds(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	hidden := filepath.Join(w.control, "session.lock")
	lock, err := appfiles.AcquireLock(hidden)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	w.shell(`beat='while :; do date +%s%N > beat; sleep 0.05; done'
if command -v setsid >/dev/null; then (setsid /bin/sh -c "$beat" </dev/null >/dev/null 2>&1 &); else
perl -MPOSIX -e 'exit if fork; POSIX::setsid(); exit if fork; close STDIN; close STDOUT; close STDERR; exec "/bin/sh", "-c", $ARGV[0]' "$beat"; fi
while [ ! -s beat ]; do sleep 0.05; done`)
	if _, err := providerprocess.TerminateSandboxed(t.Context(), providerprocess.SandboxScope{Writable: w.sandbox.Workspace, Hidden: hidden, Lock: lock}); err != nil {
		t.Fatal(err)
	}
	if !quiet(t, filepath.Join(w.sandbox.Workspace, "beat")) {
		t.Fatal("a background process survived the agent")
	}
}
