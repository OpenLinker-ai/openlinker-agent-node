package servicehost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	unitDefaultPath = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	commandTimeout  = 30 * time.Second
)

type UnitSpec struct {
	Name             string
	Executable       string
	Arguments        []string
	WorkingDirectory string
	Path             string
	HomeDir          string
	ConfigDir        string
	StopTimeout      time.Duration
}

type JobState string

const (
	JobRunning   JobState = "running"
	JobStopped   JobState = "stopped"
	JobUnsettled JobState = "unsettled"
)

type UnitState struct {
	Job      JobState
	PID      int
	Detail   string
	LastExit string
}

func (state UnitState) description() string {
	switch {
	case state.Detail != "":
		return state.Detail
	case state.Job == JobRunning || state.Job == JobStopped:
		return string(state.Job)
	}
	return "in an unconfirmed state"
}

type Manager interface {
	UnitPath(name string) string
	Unit(spec UnitSpec) ([]byte, error)
	LogFile(name string) string
	LogLocation(name string) string
	DefaultPath() string
	Start(ctx context.Context, name string) error
	Stop(ctx context.Context, name string) error
	Restart(ctx context.Context, name string) error
	Removed(ctx context.Context, name string) error
	State(ctx context.Context, name string) (UnitState, error)
	Advisories(ctx context.Context) []string
}

type CommandResult struct {
	Output   string
	ExitCode int
}

type Runner func(ctx context.Context, name string, args ...string) (CommandResult, error)

func runCommand(ctx context.Context, name string, args ...string) (CommandResult, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	result := CommandResult{Output: strings.TrimSpace(string(output))}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		result.ExitCode = exit.ExitCode()
		return result, nil
	}
	return result, err
}

func commandFailure(result CommandResult, command string) error {
	if result.Output == "" {
		return fmt.Errorf("%s failed (exit %d)", command, result.ExitCode)
	}
	return fmt.Errorf("%s failed (exit %d): %s", command, result.ExitCode, result.Output)
}

func validateUnitSpec(spec UnitSpec) error {
	if err := ValidateName(spec.Name); err != nil {
		return err
	}
	values := append([]string{spec.Executable, spec.WorkingDirectory, spec.Path, spec.HomeDir, spec.ConfigDir}, spec.Arguments...)
	for _, value := range values {
		if value == "" || containsControlCharacter(value) || strings.ContainsRune(value, '\t') {
			return errors.New("the service unit cannot hold an empty value or control characters")
		}
	}
	for _, path := range []string{spec.Executable, spec.WorkingDirectory, spec.HomeDir, spec.ConfigDir} {
		if !filepath.IsAbs(path) {
			return errors.New("the service unit needs absolute executable, working directory, home and configuration paths")
		}
	}
	if spec.StopTimeout < time.Second {
		return errors.New("the service unit needs a stop timeout of at least one second")
	}
	return nil
}

func foundOnPath(executable, searchPath string) bool {
	for _, dir := range filepath.SplitList(searchPath) {
		if !filepath.IsAbs(dir) {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, executable))
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}
