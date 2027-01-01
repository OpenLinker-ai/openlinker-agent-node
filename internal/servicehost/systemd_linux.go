//go:build linux

package servicehost

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

type systemdManager struct {
	configDir string
	user      string
	run       Runner
}

func newSystemdManager(configDir, username string, run Runner) *systemdManager {
	return &systemdManager{configDir: configDir, user: username, run: run}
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
	username := os.Getenv("USER")
	if current, err := user.Current(); err == nil && current.Username != "" {
		username = current.Username
	}
	host.HomeDir, host.ConfigDir, host.Executable = home, configDir, executable
	host.Manager = newSystemdManager(configDir, username, runCommand)
	return nil
}

func (manager *systemdManager) unit(name string) string {
	return "openlinker-agent-node-" + name + ".service"
}

func (manager *systemdManager) UnitPath(name string) string {
	return filepath.Join(manager.configDir, "systemd", "user", manager.unit(name))
}

func (manager *systemdManager) LogFile(string) string {
	return ""
}

func (manager *systemdManager) LogLocation(name string) string {
	return "journalctl --user -u " + manager.unit(name)
}

func (manager *systemdManager) DefaultPath() string {
	return unitDefaultPath
}

func systemdEscape(value string, command bool) string {
	replacements := []string{`\`, `\\`, `"`, `\"`, `%`, `%%`}
	if command {
		replacements = append(replacements, `$`, `$$`)
	}
	return strings.NewReplacer(replacements...).Replace(value)
}

func (manager *systemdManager) Unit(spec UnitSpec) ([]byte, error) {
	if err := validateUnitSpec(spec); err != nil {
		return nil, err
	}
	command := make([]string, 0, len(spec.Arguments)+1)
	for _, argument := range append([]string{spec.Executable}, spec.Arguments...) {
		command = append(command, `"`+systemdEscape(argument, true)+`"`)
	}
	lines := []string{
		"[Unit]",
		"Description=OpenLinker Agent Node (" + spec.Name + ")",
		"",
		"[Service]",
		"Type=simple",
		"ExecStart=" + strings.Join(command, " "),
		"WorkingDirectory=" + strings.ReplaceAll(spec.WorkingDirectory, "%", "%%"),
		`Environment="HOME=` + systemdEscape(spec.HomeDir, false) + `"`,
		`Environment="PATH=` + systemdEscape(spec.Path, false) + `"`,
		`Environment="XDG_CONFIG_HOME=` + systemdEscape(spec.ConfigDir, false) + `"`,
		"Restart=on-failure",
		"RestartSec=5",
		"TimeoutStopSec=" + strconv.Itoa(int(spec.StopTimeout.Seconds())),
		"KillMode=mixed",
		"",
		"[Install]",
		"WantedBy=default.target",
		"",
	}
	return []byte(strings.Join(lines, "\n")), nil
}

func (manager *systemdManager) systemctl(ctx context.Context, required bool, args ...string) (CommandResult, error) {
	result, err := manager.run(ctx, "systemctl", append([]string{"--user"}, args...)...)
	if err != nil {
		return result, err
	}
	if required && result.ExitCode != 0 {
		return result, commandFailure(result, "systemctl --user "+args[0])
	}
	return result, nil
}

func (manager *systemdManager) Start(ctx context.Context, name string) error {
	if _, err := manager.systemctl(ctx, true, "daemon-reload"); err != nil {
		return err
	}
	_, err := manager.systemctl(ctx, true, "enable", "--now", manager.unit(name))
	return err
}

func systemdUnitUnknown(result CommandResult) bool {
	for _, phrase := range []string{"not loaded", "not found", "does not exist"} {
		if strings.Contains(result.Output, phrase) {
			return true
		}
	}
	return false
}

func (manager *systemdManager) Stop(ctx context.Context, name string) error {
	disabled, err := manager.systemctl(ctx, false, "disable", "--now", manager.unit(name))
	if err != nil {
		return err
	}
	if disabled.ExitCode == 0 {
		return nil
	}
	stopped, err := manager.systemctl(ctx, false, "stop", manager.unit(name))
	if err != nil {
		return err
	}
	if stopped.ExitCode == 0 || systemdUnitUnknown(stopped) {
		return nil
	}
	return fmt.Errorf("%v; %v", commandFailure(disabled, "systemctl --user disable --now"), commandFailure(stopped, "systemctl --user stop"))
}

func (manager *systemdManager) Restart(ctx context.Context, name string) error {
	_, err := manager.systemctl(ctx, true, "restart", manager.unit(name))
	return err
}

func (manager *systemdManager) Removed(ctx context.Context, name string) error {
	if _, err := manager.systemctl(ctx, false, "daemon-reload"); err != nil {
		return err
	}
	_, err := manager.systemctl(ctx, false, "reset-failed", manager.unit(name))
	return err
}

func (manager *systemdManager) State(ctx context.Context, name string) (UnitState, error) {
	result, err := manager.systemctl(ctx, true, "show", manager.unit(name), "--property=LoadState,ActiveState,SubState,MainPID,Result,ExecMainStatus")
	if err != nil {
		return UnitState{}, err
	}
	properties := map[string]string{}
	for _, line := range strings.Split(result.Output, "\n") {
		if key, value, found := strings.Cut(strings.TrimSpace(line), "="); found {
			properties[key] = value
		}
	}
	load, active, sub := properties["LoadState"], properties["ActiveState"], properties["SubState"]
	if load != "loaded" && load != "not-found" {
		return UnitState{}, fmt.Errorf("systemctl --user show reported the load state %q, which does not tell whether the service runs", load)
	}
	state := UnitState{Job: JobUnsettled, Detail: active}
	if sub != "" && sub != active {
		state.Detail = active + " (" + sub + ")"
	}
	pid, pidErr := strconv.Atoi(properties["MainPID"])
	if pidErr == nil && pid > 0 {
		state.PID = pid
	}
	if outcome := properties["Result"]; outcome != "" && outcome != "success" {
		state.LastExit = outcome + " (status " + properties["ExecMainStatus"] + ")"
	}
	switch active {
	case "active":
		if sub == "running" && state.PID > 0 {
			state.Job, state.Detail = JobRunning, sub
		}
	case "inactive", "failed":
		if pidErr == nil && pid == 0 {
			state.Job = JobStopped
			if load == "not-found" {
				return UnitState{Job: JobStopped, Detail: "not loaded"}, nil
			}
		}
	case "activating", "deactivating", "reloading", "maintenance", "refreshing":
	default:
		return UnitState{}, fmt.Errorf("systemctl --user show reported an unknown active state %q", active)
	}
	return state, nil
}

func (manager *systemdManager) Advisories(ctx context.Context) []string {
	enable := "loginctl enable-linger " + manager.user
	result, err := manager.run(ctx, "loginctl", "show-user", manager.user, "--property=Linger")
	if err == nil && result.ExitCode == 0 {
		switch strings.TrimSpace(result.Output) {
		case "Linger=yes":
			return nil
		case "Linger=no":
			return []string{"lingering is off for this user: the service stops when you log out and does not start at boot. To keep it running, run: " + enable}
		}
	}
	return []string{"whether lingering is enabled could not be determined; without it the service stops when you log out and does not start at boot. To keep it running, run: " + enable}
}
