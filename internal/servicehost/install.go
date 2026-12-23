package servicehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
)

const maximumSymlinks = 255

type InstallOptions struct {
	Name    string
	EnvFile string
}

type InstallReport struct {
	Name        string
	UnitPath    string
	EnvPath     string
	LogLocation string
	Connected   bool
	Warnings    []string
}

func readEnvironmentFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("env file: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("env file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("env file: not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maximumEnvironmentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("env file: %w", err)
	}
	return raw, nil
}

func canonicalPath(path string) string {
	separator := string(filepath.Separator)
	remaining := strings.Split(filepath.Clean(path), separator)
	resolved := separator
	for links := 0; len(remaining) > 0; {
		part := remaining[0]
		remaining = remaining[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}
		candidate := filepath.Join(resolved, part)
		info, err := os.Lstat(candidate)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			resolved = candidate
			continue
		}
		target, err := os.Readlink(candidate)
		if links++; err != nil || links > maximumSymlinks {
			return filepath.Clean(path)
		}
		if filepath.IsAbs(target) {
			resolved = separator
		}
		remaining = append(strings.Split(filepath.Clean(target), separator), remaining...)
	}
	return resolved
}

func sameDirectory(first, second string) bool {
	if !filepath.IsAbs(first) || !filepath.IsAbs(second) {
		return false
	}
	if canonicalPath(first) == canonicalPath(second) {
		return true
	}
	firstInfo, firstErr := os.Stat(first)
	secondInfo, secondErr := os.Stat(second)
	return firstErr == nil && secondErr == nil && os.SameFile(firstInfo, secondInfo)
}

func (host *Host) rejectSharedDataDir(name, dataDir string) error {
	names, err := host.instanceNames()
	if err != nil {
		return err
	}
	for _, other := range names {
		if other == name || !pathExists(host.Manager.UnitPath(other)) {
			continue
		}
		raw, err := os.ReadFile(host.EnvPath(other))
		if err != nil {
			return fmt.Errorf("the configuration of installed service %q cannot be read, so its data directory cannot be compared: %w", other, err)
		}
		environment, err := ParseEnvironment(raw)
		if err != nil {
			return fmt.Errorf("the configuration of installed service %q cannot be read, so its data directory cannot be compared: %w", other, err)
		}
		otherDataDir, _ := environment.Lookup(host.DataDirKey)
		if sameDirectory(dataDir, strings.TrimSpace(otherDataDir)) {
			return fmt.Errorf("%w: service %q already uses it; two Workers never share a data directory", ErrDataDirConflict, other)
		}
	}
	return nil
}

func (host *Host) executableWarning(environment Environment, executable string) (string, bool) {
	if executable == "" || filepath.IsAbs(executable) {
		return "", false
	}
	searchPath := host.Manager.DefaultPath()
	if configured, ok := environment.Lookup("PATH"); ok {
		searchPath = configured
	}
	if !strings.ContainsRune(executable, filepath.Separator) && foundOnPath(executable, searchPath) {
		return "", false
	}
	return fmt.Sprintf("%q is not an absolute path and was not found on the service PATH (%s); a background service does not inherit the PATH of your shell. Use an absolute path, or set PATH in the env file.", executable, searchPath), true
}

func prepareLogFile(path string) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

func (host *Host) Install(ctx context.Context, options InstallOptions) (InstallReport, error) {
	if err := host.supported(); err != nil {
		return InstallReport{}, err
	}
	name := options.Name
	if err := ValidateName(name); err != nil {
		return InstallReport{}, err
	}
	raw, err := readEnvironmentFile(options.EnvFile)
	if err != nil {
		return InstallReport{}, err
	}
	environment, err := ParseEnvironment(raw)
	if err != nil {
		return InstallReport{}, fmt.Errorf("env file: %w", err)
	}
	settings, err := host.Validate(environment)
	if err != nil {
		return InstallReport{}, fmt.Errorf("configuration: %w", err)
	}
	if err := RequireAbsoluteDataDir(host.DataDirKey, settings.DataDir); err != nil {
		return InstallReport{}, err
	}
	unitPath := host.Manager.UnitPath(name)
	if pathExists(unitPath) {
		return InstallReport{}, fmt.Errorf("%w: %q; uninstall it first, or use \"service restart\"", ErrAlreadyInstalled, name)
	}
	if err := host.rejectSharedDataDir(name, settings.DataDir); err != nil {
		return InstallReport{}, err
	}
	unit, err := host.Manager.Unit(UnitSpec{
		Name:             name,
		Executable:       host.Executable,
		Arguments:        []string{"service", "run", "--name", name},
		WorkingDirectory: host.HomeDir,
		Path:             host.Manager.DefaultPath(),
		StopTimeout:      host.StopTimeout,
	})
	if err != nil {
		return InstallReport{}, err
	}
	report := InstallReport{Name: name, UnitPath: unitPath, EnvPath: host.EnvPath(name), LogLocation: host.Manager.LogLocation(name)}
	if warning, ok := host.executableWarning(environment, settings.Executable); ok {
		report.Warnings = append(report.Warnings, warning)
	}

	dir := host.ServiceDir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return InstallReport{}, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return InstallReport{}, err
	}
	if err := appfiles.WritePrivateFile(report.EnvPath, raw); err != nil {
		return InstallReport{}, fmt.Errorf("write %s: %w", EnvFileName, err)
	}
	clearStartFiles(dir)
	startID, err := host.NewStartID()
	if err != nil {
		return InstallReport{}, err
	}
	if !validStartID(startID) {
		return InstallReport{}, errors.New("the start identifier is malformed")
	}
	if err := appfiles.WritePrivateFile(filepath.Join(dir, startRequestName), []byte(startID+"\n")); err != nil {
		return InstallReport{}, err
	}
	if err := prepareLogFile(host.Manager.LogFile(name)); err != nil {
		clearStartFiles(dir)
		return InstallReport{}, fmt.Errorf("prepare the service log: %w", err)
	}
	if err := appfiles.WritePrivateFile(unitPath, unit); err != nil {
		clearStartFiles(dir)
		return InstallReport{}, fmt.Errorf("write the service unit: %w", err)
	}
	if err := host.Manager.Start(ctx, name); err != nil {
		return InstallReport{Warnings: report.Warnings}, host.rollback(ctx, name, err)
	}
	connected, err := host.awaitStart(ctx, name, dir, startID)
	if err != nil {
		return InstallReport{Warnings: report.Warnings}, host.rollback(ctx, name, err)
	}
	clearStartFiles(dir)
	report.Connected = connected
	report.Warnings = append(report.Warnings, host.Manager.Advisories(ctx)...)
	return report, nil
}

func (host *Host) awaitStart(ctx context.Context, name, dir, startID string) (bool, error) {
	deadline := host.Now().Add(host.StartTimeout)
	locked, pid := false, 0
	for {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("the install was interrupted: %v", err)
		}
		if current, found := readMarker(dir, startID); found {
			pid = current.PID
			switch current.Phase {
			case PhaseExited:
				return false, exitedError(current)
			case PhaseReady:
				return true, host.confirmProcess(ctx, name, pid)
			case PhaseLocked:
				locked = true
			}
			if pid > 0 && !host.ProcessAlive(pid) {
				if again, ok := readMarker(dir, startID); ok && again.Phase == PhaseExited {
					return false, exitedError(again)
				}
				return false, errors.New("the service process exited without reporting why; see the service log")
			}
		}
		if !host.Now().Before(deadline) {
			break
		}
		host.Sleep(host.PollInterval)
	}
	if !locked {
		return false, fmt.Errorf("the service did not take the data directory lock within %s", host.StartTimeout)
	}
	return false, host.confirmProcess(ctx, name, pid)
}

func exitedError(value marker) error {
	if value.Reason == "" {
		return errors.New("the service exited")
	}
	return fmt.Errorf("the service exited: %s", value.Reason)
}

func (host *Host) confirmProcess(ctx context.Context, name string, pid int) error {
	state, err := host.Manager.State(ctx, name)
	if err != nil || state.PID == 0 || pid == 0 || state.PID == pid {
		return nil
	}
	return fmt.Errorf("another process (pid %d) answered for this start while the service manager runs pid %d", pid, state.PID)
}

func (host *Host) rollback(ctx context.Context, name string, cause error) error {
	stopErr := host.stopAndRemove(context.WithoutCancel(ctx), name)
	clearStartFiles(host.ServiceDir(name))
	if stopErr != nil {
		return fmt.Errorf("%w: %v; %w: %v; run \"openlinker-agent-node service uninstall --name %s\" once the service manager responds", ErrStartFailed, cause, ErrRollbackIncomplete, stopErr, name)
	}
	return fmt.Errorf("%w: %v; the service unit was removed and %s was kept", ErrStartFailed, cause, host.EnvPath(name))
}
