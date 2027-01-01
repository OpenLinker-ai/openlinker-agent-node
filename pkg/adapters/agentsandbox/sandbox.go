package agentsandbox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const systemSearchPath = "/usr/bin:/bin:/usr/sbin:/sbin"

type Model struct {
	Port   int
	Socket string
}

type Sandbox struct {
	Programs     []*Runtime
	ReadPaths    []string
	Workspace    string
	Home         string
	Temp         string
	PolicyPath   string
	Sockets      []string
	Model        Model
	MaxFileBytes uint64
	MaxProcesses int
	Environment  map[string]string
}

func (sandbox Sandbox) Command(ctx context.Context, program string, arguments ...string) (*exec.Cmd, func() error, error) {
	resolved, err := sandbox.resolve()
	if err != nil {
		return nil, nil, err
	}
	if !filepath.IsAbs(program) || !plainText(program) {
		return nil, nil, errors.New("the sandboxed program needs an absolute path")
	}
	environment, err := resolved.environment()
	if err != nil {
		return nil, nil, err
	}
	limits, err := resolved.limitCommands()
	if err != nil {
		return nil, nil, err
	}
	command, release, err := resolved.launch(ctx, limits, append([]string{program}, arguments...))
	if err != nil {
		return nil, nil, err
	}
	command.Dir, command.Env = resolved.Workspace, environment
	providerprocess.Configure(command)
	return command, release, nil
}

func (sandbox Sandbox) resolve() (Sandbox, error) {
	for name, path := range map[string]*string{"workspace": &sandbox.Workspace, "home directory": &sandbox.Home, "temporary directory": &sandbox.Temp, "policy file": &sandbox.PolicyPath} {
		resolved, err := existing(*path)
		if err != nil {
			return sandbox, fmt.Errorf("the agent sandbox needs an existing %s: %w", name, err)
		}
		*path = resolved
	}
	for _, list := range []*[]string{&sandbox.ReadPaths, &sandbox.Sockets} {
		resolved := make([]string, 0, len(*list))
		for _, path := range *list {
			path, err := existing(path)
			if err != nil {
				return sandbox, fmt.Errorf("a path granted to the agent is unusable: %w", err)
			}
			resolved = append(resolved, path)
		}
		*list = resolved
	}
	for _, socket := range sandbox.Sockets {
		if info, err := os.Stat(socket); err != nil || info.Mode().Type() != os.ModeSocket {
			return sandbox, errors.New("a socket granted to the agent is not a socket")
		}
	}
	if sandbox.Model.Port < 0 || sandbox.Model.Port > 65535 {
		return sandbox, errors.New("the model port is invalid")
	}
	for _, program := range sandbox.Programs {
		for _, path := range slices.Concat(program.Files, program.Trees, program.Search, slices.Collect(maps.Keys(program.Links))) {
			if !plainText(path) {
				return sandbox, errors.New("the agent program is installed at a path with control characters")
			}
		}
	}
	return sandbox, nil
}

func existing(path string) (string, error) {
	if !filepath.IsAbs(path) || !plainText(path) {
		return "", errors.New("it must be an absolute path without control characters")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errors.New("it does not exist")
	}
	return resolved, nil
}

func plainText(value string) bool {
	return !strings.ContainsFunc(value, func(char rune) bool { return char < ' ' || char == 0x7f })
}

func (sandbox Sandbox) environment() ([]string, error) {
	search := []string{}
	for _, program := range sandbox.Programs {
		for _, directory := range program.Search {
			if !slices.Contains(search, directory) {
				search = append(search, directory)
			}
		}
	}
	temporary := sandbox.temporaryDirectory()
	values := map[string]string{
		"HOME": sandbox.Home, "PATH": strings.Join(append(search, systemSearchPath), ":"), "TMPDIR": temporary, "TMP": temporary, "TEMP": temporary,
		"SHELL": "/bin/sh", "TERM": "dumb", "NO_COLOR": "1", "LANG": systemLocale, "OPENSSL_CONF": "/dev/null",
	}
	for name, value := range sandbox.Environment {
		if _, controlled := values[name]; controlled || name == "USER" || name == "LOGNAME" {
			return nil, fmt.Errorf("the agent variable %s is controlled by the sandbox", name)
		}
		if name == "" || strings.Contains(name, "=") || !plainText(name) || !plainText(value) {
			return nil, errors.New("an agent variable must be a single line")
		}
		values[name] = value
	}
	environment := make([]string, 0, len(values)+2)
	for _, name := range slices.Sorted(maps.Keys(values)) {
		environment = append(environment, name+"="+values[name])
	}
	return append(environment, identity()...), nil
}

func identity() []string { return providerprocess.WithIdentity(nil) }

func (sandbox Sandbox) limitCommands() (string, error) {
	commands := []string{"ulimit -c 0"}
	if sandbox.MaxFileBytes > 0 {
		commands = append(commands, fmt.Sprintf("ulimit -f %d", max(1, sandbox.MaxFileBytes/fileLimitUnit)))
	}
	script := strings.Join(commands, " && ") + " || exit 125\n"
	if sandbox.MaxProcesses > 0 {
		running, err := ownTasks()
		if err != nil {
			return "", errors.New("the running processes of this account could not be counted")
		}
		allowed := running + taskAllowance(sandbox.MaxProcesses)
		script += fmt.Sprintf("ulimit -u %[1]d 2>/dev/null || ulimit -p %[1]d 2>/dev/null || :\n", allowed)
	}
	return script, nil
}
