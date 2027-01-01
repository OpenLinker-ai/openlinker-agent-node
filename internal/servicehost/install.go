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
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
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
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("env file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("env file: not a regular file")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|openNonBlock, 0)
	if err != nil {
		return nil, fmt.Errorf("env file: %w", err)
	}
	defer file.Close()
	info, err = file.Stat()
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

type resolvedPath struct {
	existing os.FileInfo
	missing  []string
}

func existingPrefix(path string) (prefix string, info os.FileInfo, rest []string, err error) {
	separator := string(filepath.Separator)
	parts := strings.Split(path, separator)
	for count := len(parts); count > 0; count-- {
		prefix = strings.Join(parts[:count], separator)
		if prefix == "" {
			prefix = separator
		}
		info, err = os.Stat(prefix)
		if err == nil {
			return prefix, info, parts[count:], nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", nil, nil, fmt.Errorf("inspect %s: %w", prefix, err)
		}
	}
	return "", nil, nil, fmt.Errorf("inspect %s: no existing directory", path)
}

func resolvePath(path string) (resolvedPath, error) {
	separator := string(filepath.Separator)
	path = filepath.Clean(path)
	for links := 0; links <= maximumSymlinks; links++ {
		prefix, info, rest, err := existingPrefix(path)
		if err != nil {
			return resolvedPath{}, err
		}
		missing := make([]string, 0, len(rest))
		for _, part := range rest {
			switch part {
			case "", ".":
			case "..":
				return resolvedPath{}, fmt.Errorf("%s climbs out of a directory that does not exist yet", path)
			default:
				missing = append(missing, part)
			}
		}
		if len(missing) == 0 {
			return resolvedPath{existing: info}, nil
		}
		link := prefix + separator + missing[0]
		entry, err := os.Lstat(link)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return resolvedPath{existing: info, missing: missing}, nil
		case err != nil:
			return resolvedPath{}, fmt.Errorf("inspect %s: %w", link, err)
		case entry.Mode()&os.ModeSymlink == 0:
			continue
		}
		target, err := os.Readlink(link)
		if err != nil || target == "" {
			return resolvedPath{}, fmt.Errorf("resolve %s: unreadable symbolic link", link)
		}
		if !filepath.IsAbs(target) {
			target = prefix + separator + target
		}
		path = strings.Join(append([]string{target}, missing[1:]...), separator)
	}
	return resolvedPath{}, fmt.Errorf("resolve %s: too many symbolic links", path)
}

func sameDirectory(first, second string) (bool, error) {
	left, err := resolvePath(first)
	if err != nil {
		return false, err
	}
	right, err := resolvePath(second)
	if err != nil {
		return false, err
	}
	if len(left.missing) != len(right.missing) {
		return false, nil
	}
	for index := range left.missing {
		if !strings.EqualFold(left.missing[index], right.missing[index]) {
			return false, nil
		}
	}
	return os.SameFile(left.existing, right.existing), nil
}

func (host *Host) rejectSharedDataDir(name, dataDir string) error {
	names, err := host.instanceNames()
	if err != nil {
		return err
	}
	for _, other := range names {
		if other == name {
			continue
		}
		installed, err := pathPresent(host.Manager.UnitPath(other))
		if err != nil {
			return fmt.Errorf("installed service %q cannot be inspected, so its data directory cannot be compared: %w", other, err)
		}
		if !installed {
			continue
		}
		raw, err := readManagedFile(host.EnvPath(other), maximumEnvironmentBytes)
		if err != nil {
			return fmt.Errorf("the configuration of installed service %q cannot be read, so its data directory cannot be compared: %w", other, err)
		}
		environment, err := ParseEnvironment(raw)
		if err != nil {
			return fmt.Errorf("the configuration of installed service %q cannot be read, so its data directory cannot be compared: %w", other, err)
		}
		otherDataDir, _ := environment.Lookup(host.DataDirKey)
		otherDataDir = strings.TrimSpace(otherDataDir)
		if !filepath.IsAbs(otherDataDir) {
			return fmt.Errorf("installed service %q has no absolute %s, so its data directory cannot be compared; fix or uninstall it first", other, host.DataDirKey)
		}
		same, err := sameDirectory(dataDir, otherDataDir)
		if err != nil {
			return fmt.Errorf("the data directory of installed service %q cannot be compared: %w", other, err)
		}
		if same {
			return fmt.Errorf("%w: service %q already uses it; two Workers never share a data directory", ErrDataDirConflict, other)
		}
	}
	return nil
}

func (host *Host) executableWarning(environment Environment, settings Settings) (string, bool) {
	executable := settings.Executable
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
	setting := settings.ExecutableSetting
	if setting == "" {
		setting = "the adapter"
	}
	return fmt.Sprintf("the executable configured by %s (or its default) is not an absolute path and was not found on the service PATH; a background service does not inherit the PATH of your shell. Use an absolute path, or set PATH in the env file.", setting), true
}

func prepareLogFile(path string) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	if err := ensurePrivateDirectory(dir); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s is not a regular file", ErrUnsafePath, path)
		}
		if !providersession.OwnedByCurrentUser(info) {
			return fmt.Errorf("%w: %s is not owned by the current user", ErrUnsafePath, path)
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|openNoFollow, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !providersession.OwnedByCurrentUser(opened) {
		return fmt.Errorf("%w: %s is not a regular file owned by the current user", ErrUnsafePath, path)
	}
	return file.Chmod(0o600)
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
	release, err := host.lockManagement()
	if err != nil {
		return InstallReport{}, err
	}
	defer release()
	return host.installLocked(ctx, name, raw, environment, settings)
}

func (host *Host) installLocked(ctx context.Context, name string, raw []byte, environment Environment, settings Settings) (InstallReport, error) {
	dir := host.ServiceDir(name)
	dirPresent, err := host.serviceDirPresent(name)
	if err != nil {
		return InstallReport{}, err
	}
	if dirPresent {
		pending, _, err := pendingInstallState(dir)
		if err != nil {
			return InstallReport{}, err
		}
		if pending {
			return InstallReport{}, incompleteError(name)
		}
	}
	unitPath := host.Manager.UnitPath(name)
	unitPresent, err := pathPresent(unitPath)
	if err != nil {
		return InstallReport{}, err
	}
	if unitPresent {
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
		HomeDir:          host.HomeDir,
		ConfigDir:        host.ConfigDir,
		StopTimeout:      host.StopTimeout,
	})
	if err != nil {
		return InstallReport{}, err
	}
	report := InstallReport{Name: name, UnitPath: unitPath, EnvPath: host.EnvPath(name), LogLocation: host.Manager.LogLocation(name)}
	if warning, ok := host.executableWarning(environment, settings); ok {
		report.Warnings = append(report.Warnings, warning)
	}
	if err := prepareLogFile(host.Manager.LogFile(name)); err != nil {
		return InstallReport{}, fmt.Errorf("prepare the service log: %w", err)
	}
	startID, err := host.NewStartID()
	if err != nil {
		return InstallReport{}, err
	}
	if !validStartID(startID) {
		return InstallReport{}, errors.New("the start identifier is malformed")
	}

	if err := ensurePrivateDirectory(dir); err != nil {
		return InstallReport{}, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return InstallReport{}, err
	}
	releaseInstall, err := host.lockInstall(name)
	if err != nil {
		return InstallReport{}, err
	}
	defer releaseInstall()
	if err := host.write(report.EnvPath, raw); err != nil {
		return InstallReport{}, fmt.Errorf("write %s: %w", EnvFileName, err)
	}
	clearStartFiles(dir)
	unpublish := func(cause error) (InstallReport, error) {
		clearStartFiles(dir)
		_ = os.Remove(filepath.Join(dir, pendingInstallName))
		return InstallReport{}, cause
	}
	pending, err := encodePendingInstall(startID)
	if err != nil {
		return unpublish(err)
	}
	if err := host.write(filepath.Join(dir, pendingInstallName), pending); err != nil {
		return unpublish(fmt.Errorf("record the pending install: %w", err))
	}
	if err := host.write(filepath.Join(dir, startRequestName), []byte(startID+"\n")); err != nil {
		return unpublish(err)
	}
	if err := host.write(unitPath, unit); err != nil {
		_ = os.Remove(unitPath)
		return unpublish(fmt.Errorf("write the service unit: %w", err))
	}
	if err := host.Manager.Start(ctx, name); err != nil {
		return InstallReport{Warnings: report.Warnings}, host.rollback(ctx, name, err)
	}
	connected, err := host.awaitStart(ctx, name, dir, startID)
	if err != nil {
		return InstallReport{Warnings: report.Warnings}, host.rollback(ctx, name, err)
	}
	if err := os.Remove(filepath.Join(dir, pendingInstallName)); err != nil {
		return InstallReport{Warnings: report.Warnings}, host.rollback(ctx, name, fmt.Errorf("the install could not be committed: %w", err))
	}
	clearStartFiles(dir)
	report.Connected = connected
	report.Warnings = append(report.Warnings, host.Manager.Advisories(ctx)...)
	return report, nil
}

func (host *Host) lockInstall(name string) (func(), error) {
	path := filepath.Join(host.ServiceDir(name), installLockName)
	lock, err := appfiles.AcquireLock(path)
	if errors.Is(err, appfiles.ErrLockBusy) {
		return nil, fmt.Errorf("%w: the install lock of service %q is held", ErrBusy, name)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the install lock of service %q is not usable", ErrUnsafePath, name)
	}
	return func() {
		_ = os.Remove(path)
		_ = lock.Release()
	}, nil
}

func incompleteError(name string) error {
	return fmt.Errorf("%w: %q; run \"openlinker-agent-node service uninstall --name %s\" and install again", ErrInstallIncomplete, name, name)
}

type confirmation int

const (
	confirmationPending confirmation = iota
	confirmationHeld
	confirmationForeign
)

func (host *Host) observeManager(ctx context.Context, name string, reporter marker) (confirmation, string) {
	state, err := host.Manager.State(ctx, name)
	switch {
	case err != nil:
		return confirmationPending, "it could not be asked: " + err.Error()
	case state.Job != JobRunning:
		return confirmationPending, "it reports the service as " + state.description()
	case state.PID <= 0:
		return confirmationPending, "it reports no process (" + state.description() + ")"
	case state.PID != reporter.PID:
		return confirmationForeign, fmt.Sprintf("another process (pid %d) answered for this start while the service manager runs pid %d", reporter.PID, state.PID)
	}
	return confirmationHeld, ""
}

func (host *Host) awaitStart(ctx context.Context, name, dir, startID string) (bool, error) {
	deadline := host.Now().Add(host.StartTimeout)
	var reporter *marker
	managerAnswer := ""
	for {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("the install was interrupted: %v", err)
		}
		expired := !host.Now().Before(deadline)
		current, found := readMarker(dir, startID)
		if found {
			if reporter == nil {
				first := current
				reporter = &first
			}
			if current.PID != reporter.PID || current.RunID != reporter.RunID {
				return false, errors.New("the reporting process changed during confirmation")
			}
			if current.Phase == PhaseExited {
				return false, exitedError(current)
			}
			if current.PID <= 0 || !host.ProcessAlive(current.PID) {
				if again, ok := readMarker(dir, startID); ok && again.Phase == PhaseExited {
					return false, exitedError(again)
				}
				return false, errors.New("the service process exited without reporting why; see the service log")
			}
			if current.Phase == PhaseReady || current.Phase == PhaseLocked {
				outcome, answer := host.observeManager(ctx, name, current)
				if outcome == confirmationForeign {
					return false, errors.New(answer)
				}
				managerAnswer = answer
				if outcome == confirmationHeld && (current.Phase == PhaseReady || expired) {
					return host.commitStart(ctx, dir, startID, current)
				}
			}
		}
		if expired {
			break
		}
		host.Sleep(host.PollInterval)
	}
	if reporter == nil {
		return false, fmt.Errorf("the service did not take the data directory lock within %s", host.StartTimeout)
	}
	if managerAnswer == "" {
		return false, fmt.Errorf("the service did not take the data directory lock within %s", host.StartTimeout)
	}
	return false, fmt.Errorf("the service manager did not confirm a running service within %s: %s", host.StartTimeout, managerAnswer)
}

func (host *Host) commitStart(ctx context.Context, dir, startID string, confirmed marker) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("the install was interrupted: %v", err)
	}
	latest, found := readMarker(dir, startID)
	if !found || latest.PID != confirmed.PID || latest.RunID != confirmed.RunID {
		return false, errors.New("the reporting process changed during confirmation")
	}
	if latest.Phase == PhaseExited {
		return false, exitedError(latest)
	}
	if latest.Phase != PhaseReady && latest.Phase != PhaseLocked {
		return false, errors.New("the service reported an unexpected state during confirmation")
	}
	if !host.ProcessAlive(latest.PID) {
		return false, errors.New("the service process exited without reporting why; see the service log")
	}
	return latest.Phase == PhaseReady, nil
}

func exitedError(value marker) error {
	if value.Reason == ReasonNone {
		return errors.New("the service exited")
	}
	return fmt.Errorf("the service exited: %s", value.Reason.Description())
}

func (host *Host) rollback(ctx context.Context, name string, cause error) error {
	dir := host.ServiceDir(name)
	stopErr := host.stopAndRemove(context.WithoutCancel(ctx), name)
	clearStartFiles(dir)
	if stopErr != nil {
		return fmt.Errorf("%w: %v; %w: %v; run \"openlinker-agent-node service uninstall --name %s\" once the service manager responds", ErrStartFailed, cause, ErrRollbackIncomplete, stopErr, name)
	}
	if err := os.Remove(filepath.Join(dir, pendingInstallName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %v; %w: %v; run \"openlinker-agent-node service uninstall --name %s\"", ErrStartFailed, cause, ErrRollbackIncomplete, err, name)
	}
	return fmt.Errorf("%w: %v; the service unit was removed and %s was kept (logs: %s)", ErrStartFailed, cause, host.EnvPath(name), host.Manager.LogLocation(name))
}
