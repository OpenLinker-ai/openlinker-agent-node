package servicehost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type UninstallOptions struct {
	Name     string
	PurgeEnv bool
}

type UninstallReport struct {
	Name        string
	UnitRemoved bool
	EnvPath     string
	EnvRemoved  bool
}

type Status struct {
	Name           string `json:"name"`
	Installed      bool   `json:"installed"`
	Incomplete     bool   `json:"install_incomplete"`
	UnitPath       string `json:"unit_path"`
	EnvPath        string `json:"env_path"`
	EnvPresent     bool   `json:"env_present"`
	Active         bool   `json:"active"`
	State          string `json:"state"`
	PID            int    `json:"pid,omitempty"`
	Connected      bool   `json:"connected"`
	Phase          string `json:"phase,omitempty"`
	LastExit       string `json:"last_exit,omitempty"`
	LastExitReason string `json:"last_exit_reason,omitempty"`
	LogLocation    string `json:"log_location"`
	Note           string `json:"note"`
}

type presence struct {
	unit bool
	dir  bool
}

func (host *Host) known(name string) (presence, error) {
	if err := host.supported(); err != nil {
		return presence{}, err
	}
	if err := ValidateName(name); err != nil {
		return presence{}, err
	}
	unit, err := pathPresent(host.Manager.UnitPath(name))
	if err != nil {
		return presence{}, err
	}
	dir, err := host.serviceDirPresent(name)
	if err != nil {
		return presence{}, err
	}
	if !unit && !dir {
		return presence{}, fmt.Errorf("service %q: %w", name, ErrNotInstalled)
	}
	return presence{unit: unit, dir: dir}, nil
}

func (host *Host) knownLocked(name string) (presence, func(), error) {
	if _, err := host.known(name); err != nil {
		return presence{}, nil, err
	}
	release, err := host.lockManagement()
	if err != nil {
		return presence{}, nil, err
	}
	found, err := host.known(name)
	if err != nil {
		release()
		return presence{}, nil, err
	}
	return found, release, nil
}

func (host *Host) Uninstall(ctx context.Context, options UninstallOptions) (UninstallReport, error) {
	found, release, err := host.knownLocked(options.Name)
	if err != nil {
		return UninstallReport{}, err
	}
	defer release()
	name := options.Name
	report := UninstallReport{Name: name, EnvPath: host.EnvPath(name)}
	if err := host.stopAndRemove(ctx, name); err != nil {
		return report, err
	}
	report.UnitRemoved = found.unit
	if !found.dir {
		return report, nil
	}
	dir := host.ServiceDir(name)
	clearStartFiles(dir)
	if err := os.Remove(filepath.Join(dir, pendingInstallName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, err
	}
	_ = os.Remove(filepath.Join(dir, installLockName))
	if !options.PurgeEnv {
		return report, nil
	}
	err = os.Remove(report.EnvPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, err
	}
	report.EnvRemoved = err == nil
	_ = os.Remove(filepath.Join(dir, statusFileName))
	_ = os.Remove(dir)
	return report, nil
}

func (host *Host) Restart(ctx context.Context, name string) error {
	found, release, err := host.knownLocked(name)
	if err != nil {
		return err
	}
	defer release()
	if !found.unit {
		return fmt.Errorf("service %q: %w", name, ErrNotInstalled)
	}
	if found.dir {
		pending, _, err := pendingInstallState(host.ServiceDir(name))
		if err != nil {
			return err
		}
		if pending {
			return incompleteError(name)
		}
	}
	if err := host.Manager.Restart(ctx, name); err != nil {
		return fmt.Errorf("restart service %q: %w", name, err)
	}
	return nil
}

func (host *Host) Status(ctx context.Context, name string) (Status, error) {
	found, err := host.known(name)
	if err != nil {
		return Status{}, err
	}
	status := Status{
		Name:        name,
		Installed:   found.unit,
		UnitPath:    host.Manager.UnitPath(name),
		EnvPath:     host.EnvPath(name),
		State:       "not installed",
		LogLocation: host.Manager.LogLocation(name),
		Note:        SerialAdmissionNote,
	}
	latest, reported := marker{}, false
	if found.dir {
		dir := host.ServiceDir(name)
		if status.EnvPresent, err = pathPresent(status.EnvPath); err != nil {
			return Status{}, err
		}
		if status.Incomplete, _, err = pendingInstallState(dir); err != nil {
			return Status{}, err
		}
		latest, reported = readMarkerFile(filepath.Join(dir, statusFileName))
	}
	if reported && latest.Phase == PhaseExited {
		status.Phase, status.LastExitReason = string(latest.Phase), latest.Reason.Description()
	}
	state, err := host.Manager.State(ctx, name)
	switch {
	case err != nil:
		status.State = "unknown: " + err.Error()
	case found.unit || state.Job != JobStopped:
		status.Active, status.PID, status.State, status.LastExit = state.Job != JobStopped, state.PID, state.description(), state.LastExit
		if !found.unit {
			status.State += ", although the unit file is missing"
		}
		if reported && state.PID > 0 && latest.PID == state.PID {
			status.Phase = string(latest.Phase)
			status.Connected = latest.Phase == PhaseReady && state.Job == JobRunning && !status.Incomplete
		}
	}
	if status.Incomplete {
		status.State = "installation incomplete (" + status.State + "); run \"openlinker-agent-node service uninstall --name " + name + "\" and install again"
	}
	return status, nil
}

func (host *Host) StatusAll(ctx context.Context) ([]Status, error) {
	if err := host.supported(); err != nil {
		return nil, err
	}
	names, err := host.instanceNames()
	if err != nil {
		return nil, err
	}
	statuses := make([]Status, 0, len(names))
	for _, name := range names {
		status, err := host.Status(ctx, name)
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}
