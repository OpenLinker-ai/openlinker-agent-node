//go:build darwin

package servicehost

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	launchdLabelPrefix   = "ai.openlinker.agent-node."
	launchdNoSuchProcess = 3
	launchdInProgress    = 36
	launchdNotFound      = 113
)

type launchdManager struct {
	home string
	uid  int
	run  Runner
}

func newLaunchdManager(home string, uid int, run Runner) *launchdManager {
	return &launchdManager{home: home, uid: uid, run: run}
}

func configurePlatform(host *Host) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve the home directory: %w", err)
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return fmt.Errorf("resolve the user configuration directory: %w", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve this executable: %w", err)
	}
	host.HomeDir, host.ConfigDir, host.Executable = home, configDir, executable
	host.Manager = newLaunchdManager(home, os.Getuid(), runCommand)
	return nil
}

func (manager *launchdManager) label(name string) string {
	return launchdLabelPrefix + name
}

func (manager *launchdManager) domain() string {
	return "gui/" + strconv.Itoa(manager.uid)
}

func (manager *launchdManager) target(name string) string {
	return manager.domain() + "/" + manager.label(name)
}

func (manager *launchdManager) UnitPath(name string) string {
	return filepath.Join(manager.home, "Library", "LaunchAgents", manager.label(name)+".plist")
}

func (manager *launchdManager) LogFile(name string) string {
	return filepath.Join(manager.home, "Library", "Logs", "openlinker-agent-node", name+".log")
}

func (manager *launchdManager) LogLocation(name string) string {
	return manager.LogFile(name)
}

func (manager *launchdManager) DefaultPath() string {
	return unitDefaultPath
}

func (manager *launchdManager) Unit(spec UnitSpec) ([]byte, error) {
	if err := validateUnitSpec(spec); err != nil {
		return nil, err
	}
	var plist bytes.Buffer
	text := func(value string) string {
		var escaped bytes.Buffer
		_ = xml.EscapeText(&escaped, []byte(value))
		return escaped.String()
	}
	key := func(indent, name string) {
		plist.WriteString(indent + "<key>" + text(name) + "</key>\n")
	}
	value := func(indent, content string) {
		plist.WriteString(indent + "<string>" + text(content) + "</string>\n")
	}
	plist.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	plist.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	plist.WriteString("<plist version=\"1.0\">\n<dict>\n")
	key("\t", "Label")
	value("\t", manager.label(spec.Name))
	key("\t", "ProgramArguments")
	plist.WriteString("\t<array>\n")
	value("\t\t", spec.Executable)
	for _, argument := range spec.Arguments {
		value("\t\t", argument)
	}
	plist.WriteString("\t</array>\n")
	key("\t", "EnvironmentVariables")
	plist.WriteString("\t<dict>\n")
	key("\t\t", "HOME")
	value("\t\t", spec.HomeDir)
	key("\t\t", "PATH")
	value("\t\t", spec.Path)
	plist.WriteString("\t</dict>\n")
	key("\t", "WorkingDirectory")
	value("\t", spec.WorkingDirectory)
	key("\t", "RunAtLoad")
	plist.WriteString("\t<true/>\n")
	key("\t", "KeepAlive")
	plist.WriteString("\t<dict>\n")
	key("\t\t", "SuccessfulExit")
	plist.WriteString("\t\t<false/>\n\t</dict>\n")
	key("\t", "ExitTimeOut")
	plist.WriteString("\t<integer>" + strconv.Itoa(int(spec.StopTimeout.Seconds())) + "</integer>\n")
	key("\t", "StandardOutPath")
	value("\t", manager.LogFile(spec.Name))
	key("\t", "StandardErrorPath")
	value("\t", manager.LogFile(spec.Name))
	plist.WriteString("</dict>\n</plist>\n")
	return plist.Bytes(), nil
}

func (manager *launchdManager) Start(ctx context.Context, name string) error {
	result, err := manager.run(ctx, "launchctl", "bootstrap", manager.domain(), manager.UnitPath(name))
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return commandFailure(result, "launchctl bootstrap")
	}
	return nil
}

func launchdServiceNotFound(result CommandResult) bool {
	return result.ExitCode == launchdNotFound || (result.ExitCode != 0 && strings.Contains(result.Output, "Could not find service"))
}

func (manager *launchdManager) Stop(ctx context.Context, name string) error {
	result, err := manager.run(ctx, "launchctl", "bootout", manager.target(name))
	if err != nil {
		return err
	}
	switch result.ExitCode {
	case 0, launchdNoSuchProcess, launchdInProgress, launchdNotFound:
		return nil
	}
	state, stateErr := manager.State(ctx, name)
	if stateErr == nil && state.Job == JobStopped {
		return nil
	}
	return commandFailure(result, "launchctl bootout")
}

func (manager *launchdManager) Restart(ctx context.Context, name string) error {
	result, err := manager.run(ctx, "launchctl", "kickstart", "-k", manager.target(name))
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return commandFailure(result, "launchctl kickstart")
	}
	return nil
}

func (manager *launchdManager) Removed(context.Context, string) error {
	return nil
}

func (manager *launchdManager) State(ctx context.Context, name string) (UnitState, error) {
	result, err := manager.run(ctx, "launchctl", "print", manager.target(name))
	if err != nil {
		return UnitState{}, err
	}
	if launchdServiceNotFound(result) {
		return UnitState{Job: JobStopped, Detail: "not loaded"}, nil
	}
	if result.ExitCode != 0 {
		return UnitState{}, commandFailure(result, "launchctl print")
	}
	state := UnitState{Job: JobUnsettled, Detail: "loaded"}
	exitCode, signal := "", ""
	for _, line := range strings.Split(result.Output, "\n") {
		if !strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "\t\t") {
			continue
		}
		key, value, found := strings.Cut(strings.TrimSpace(line), " = ")
		if !found {
			continue
		}
		switch key {
		case "state":
			if value != "" {
				state.Detail = value
			}
		case "pid":
			if pid, err := strconv.Atoi(value); err == nil && pid > 0 {
				state.PID = pid
			}
		case "last exit code":
			exitCode = value
		case "last terminating signal":
			signal = value
		}
	}
	if signal != "" {
		state.LastExit = "signal " + signal
	} else if _, err := strconv.Atoi(exitCode); err == nil {
		state.LastExit = "exit code " + exitCode
	}
	if state.Detail == "running" && state.PID > 0 {
		state.Job = JobRunning
	}
	return state, nil
}

func (manager *launchdManager) Advisories(context.Context) []string {
	return nil
}
