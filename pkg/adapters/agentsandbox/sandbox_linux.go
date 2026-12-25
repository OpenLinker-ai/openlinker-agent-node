package agentsandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/provideroutput"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const (
	launcherName    = "bwrap"
	relayName       = "socat"
	limiterShell    = "/bin/sh"
	fileLimitUnit   = 512
	systemLocale    = "C.UTF-8"
	modelPort       = 39217
	modelSocketName = "model.sock"
	sharedMemory    = "shm"
	threadsAllowed  = 4
	insideTemporary = "/tmp"
	insideName      = "openlinker"
	endLimit        = 5 * time.Second
	endPause        = 2 * time.Millisecond
	relayScript     = `relay=$1; shift
"$relay" -t 300 TCP4-LISTEN:%[1]d,bind=127.0.0.1,reuseaddr,fork UNIX-CONNECT:%[2]s </dev/null >/dev/null 2>&1 &
tries=0
until "$relay" -u OPEN:/dev/null TCP4:127.0.0.1:%[1]d 2>/dev/null; do
tries=$((tries + 1))
if [ "$tries" -ge 100 ]; then echo "the model connection of the agent sandbox did not start" >&2; exit 125; fi
sleep 0.05
done
`
)

var readableSystem = []string{"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d", "/etc/localtime", "/etc/timezone"}

func Available(ctx context.Context) error {
	for _, tool := range []string{launcherName, relayName} {
		if _, err := exec.LookPath(tool); err != nil {
			return fmt.Errorf("the agent sandbox requires %s; install it and start the Node again", tool)
		}
	}
	probe := exec.CommandContext(ctx, launcherName, "--unshare-all", "--unshare-user", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--", "/bin/true")
	diagnostics := &provideroutput.Tail{}
	probe.Stderr = diagnostics
	if err := probe.Run(); err != nil {
		return fmt.Errorf("the agent sandbox requires working unprivileged user namespaces: %s", provideroutput.BoundedText(strings.TrimSpace(diagnostics.String()), 300, err.Error()))
	}
	return nil
}

func ModelEndpoint(temporary string) (string, int) {
	return filepath.Join(temporary, modelSocketName), modelPort
}

func (sandbox Sandbox) temporaryDirectory() string { return insideTemporary }

func taskAllowance(processes int) int { return processes * threadsAllowed }

func ownTasks() (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	count, owner := 0, uint32(os.Getuid())
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if status, ok := info.Sys().(*syscall.Stat_t); !ok || status.Uid != owner {
			continue
		}
		count += threadCount(filepath.Join("/proc", entry.Name(), "status"))
	}
	return count, nil
}

func threadCount(path string) int {
	file, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer file.Close()
	for lines := bufio.NewScanner(file); lines.Scan(); {
		if value, found := strings.CutPrefix(lines.Text(), "Threads:"); found {
			count, _ := strconv.Atoi(strings.TrimSpace(value))
			return count
		}
	}
	return 0
}

type namespace struct {
	arguments []string
	files     []*os.File
	started   *os.File
}

func (space *namespace) add(arguments ...string) {
	space.arguments = append(space.arguments, arguments...)
}

func (space *namespace) inherit(option string, file *os.File, target ...string) {
	space.add(append([]string{option, strconv.Itoa(3 + len(space.files))}, target...)...)
	space.files = append(space.files, file)
}

func (space *namespace) supply(option string, content []byte, target ...string) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	space.inherit(option, reader, target...)
	_, err = writer.Write(content)
	return errors.Join(err, writer.Close())
}

func (space *namespace) watch() error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	space.started = reader
	space.inherit("--info-fd", writer)
	return nil
}

func (space *namespace) release() error {
	for _, file := range space.files {
		_ = file.Close()
	}
	if space.started == nil {
		return nil
	}
	defer space.started.Close()
	_ = space.started.SetReadDeadline(time.Now().Add(endLimit))
	information, err := io.ReadAll(space.started)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return providerprocess.ErrSandboxCleanup
	}
	return awaitEnd(information, endLimit)
}

func awaitEnd(information []byte, limit time.Duration) error {
	var sandbox struct {
		Process int `json:"child-pid"`
	}
	if json.Unmarshal(information, &sandbox) != nil || sandbox.Process <= 0 {
		return nil
	}
	for deadline := time.Now().Add(limit); running(sandbox.Process); time.Sleep(endPause) {
		if time.Now().After(deadline) {
			return providerprocess.ErrSandboxCleanup
		}
	}
	return nil
}

func running(process int) bool {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(process), "stat"))
	if err != nil {
		return false
	}
	state := string(raw[strings.LastIndexByte(string(raw), ')')+1:])
	return !strings.HasPrefix(state, " Z") && !strings.HasPrefix(state, " X")
}

func (sandbox Sandbox) launch(ctx context.Context, limits string, program []string) (_ *exec.Cmd, _ func() error, err error) {
	launcher, err := exec.LookPath(launcherName)
	if err != nil {
		return nil, nil, errors.New("the agent sandbox requires bwrap")
	}
	script := limits + `exec "$@"`
	if sandbox.Model.Port > 0 {
		if sandbox.Model.Port != modelPort || sandbox.Model.Socket != filepath.Join(sandbox.Temp, modelSocketName) {
			return nil, nil, errors.New("the model connection does not belong to this agent sandbox")
		}
		relay, err := Resolve(relayName, os.Getenv("PATH"))
		if err != nil {
			return nil, nil, err
		}
		sandbox.Programs = append(slices.Clone(sandbox.Programs), relay)
		script = fmt.Sprintf(relayScript, modelPort, filepath.Join(insideTemporary, modelSocketName)) + script
		program = append([]string{relay.Path}, program...)
	}
	space := &namespace{}
	defer func() {
		if err != nil {
			_ = space.release()
		}
	}()
	if err := sandbox.describe(ctx, launcher, space); err != nil {
		return nil, nil, err
	}
	space.add("--", limiterShell, "-c", script, "openlinker-agent")
	command := exec.CommandContext(ctx, launcher, append(space.arguments, program...)...)
	command.ExtraFiles = space.files
	return command, sync.OnceValue(space.release), nil
}

func (sandbox Sandbox) describe(ctx context.Context, launcher string, space *namespace) error {
	space.add("--unshare-all", "--unshare-user", "--die-with-parent", "--new-session", "--hostname", insideName)
	if raw, err := exec.CommandContext(ctx, launcher, "--help").CombinedOutput(); err == nil && strings.Contains(string(raw), "--disable-userns") {
		space.add("--disable-userns")
	}
	filter, err := kernelFilter()
	if err != nil {
		return err
	}
	if err := errors.Join(space.supply("--seccomp", filter), space.watch()); err != nil {
		return errors.New("the kernel filter of the agent sandbox cannot be prepared")
	}
	for _, root := range systemRoots() {
		info, err := os.Lstat(root)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			space.add("--ro-bind", root, root)
		} else if target, err := os.Readlink(root); err == nil {
			space.add("--symlink", target, root)
		}
	}
	for _, path := range readableSystem {
		space.add("--ro-bind-try", path, path)
	}
	for path, content := range sandbox.accounts() {
		if err := space.supply("--ro-bind-data", []byte(content), path); err != nil {
			return errors.New("the system files of the agent sandbox cannot be prepared")
		}
	}
	memory := filepath.Join(sandbox.Temp, sharedMemory)
	if err := os.Mkdir(memory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return errors.New("the shared memory directory of the agent sandbox cannot be prepared")
	}
	space.add("--proc", "/proc", "--dev", "/dev", "--bind", memory, "/dev/shm", "--bind", sandbox.Temp, insideTemporary, "--symlink", insideTemporary, "/var/tmp")
	sandbox.grant(space)
	for _, path := range []string{sandbox.Workspace, sandbox.Home, sandbox.Temp} {
		space.add("--bind", path, path)
	}
	for _, socket := range sandbox.Sockets {
		space.add("--ro-bind", socket, socket)
	}
	space.add("--remount-ro", "/dev", "--remount-ro", "/", "--chdir", sandbox.Workspace)
	return nil
}

func (sandbox Sandbox) grant(space *namespace) {
	trees := slices.Clone(sandbox.ReadPaths)
	var files []string
	links := map[string]string{}
	for _, program := range sandbox.Programs {
		trees = append(trees, program.Trees...)
		files = append(files, program.Files...)
		maps.Copy(links, program.Links)
	}
	covered := func(path string) bool {
		return slices.ContainsFunc(trees, func(tree string) bool { return tree != path && inside(tree, path) })
	}
	slices.Sort(trees)
	for _, tree := range slices.Compact(trees) {
		if !covered(tree) {
			space.add("--ro-bind", tree, tree)
		}
	}
	slices.Sort(files)
	for _, file := range slices.Compact(files) {
		if !covered(file) && !slices.Contains(trees, file) {
			space.add("--ro-bind", file, file)
		}
	}
	for _, link := range slices.Sorted(maps.Keys(links)) {
		if !covered(link) {
			space.add("--symlink", links[link], link)
		}
	}
}

func (sandbox Sandbox) accounts() map[string]string {
	name := "agent"
	for _, entry := range identity() {
		if value, found := strings.CutPrefix(entry, "USER="); found && !strings.Contains(value, ":") {
			name = value
		}
	}
	return map[string]string{
		"/etc/passwd":        fmt.Sprintf("root:x:0:0:root:/:/usr/sbin/nologin\n%s:x:%d:%d::%s:/bin/sh\nnobody:x:65534:65534:nobody:/:/usr/sbin/nologin\n", name, os.Getuid(), os.Getgid(), strings.ReplaceAll(sandbox.Home, ":", "")),
		"/etc/group":         fmt.Sprintf("root:x:0:\n%s:x:%d:\nnogroup:x:65534:\n", name, os.Getgid()),
		"/etc/hosts":         "127.0.0.1 localhost " + insideName + "\n::1 localhost ip6-localhost\n",
		"/etc/nsswitch.conf": "passwd: files\ngroup: files\nhosts: files\n",
	}
}
