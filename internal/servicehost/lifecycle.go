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

func (host *Host) known(name string) (unitInstalled bool, err error) {
	if err := host.supported(); err != nil {
		return false, err
	}
	if err := ValidateName(name); err != nil {
		return false, err
	}
	unitInstalled = pathExists(host.Manager.UnitPath(name))
	if !unitInstalled && !pathExists(host.ServiceDir(name)) {
		return false, fmt.Errorf("service %q: %w", name, ErrNotInstalled)
	}
	return unitInstalled, nil
}

func (host *Host) Uninstall(ctx context.Context, options UninstallOptions) (UninstallReport, error) {
	unitInstalled, err := host.known(options.Name)
	if err != nil {
		return UninstallReport{}, err
	}
	name := options.Name
	report := UninstallReport{Name: name, EnvPath: host.EnvPath(name)}
	if unitInstalled {
		if err := host.stopAndRemove(ctx, name); err != nil {
			return report, err
		}
		report.UnitRemoved = true
	}
	dir := host.ServiceDir(name)
	clearStartFiles(dir)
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
	unitInstalled, err := host.known(name)
	if err != nil {
		return err
	}
	if !unitInstalled {
		return fmt.Errorf("service %q: %w", name, ErrNotInstalled)
	}
	if err := host.Manager.Restart(ctx, name); err != nil {
		return fmt.Errorf("restart service %q: %w", name, err)
	}
	return nil
}

func (host *Host) Status(ctx context.Context, name string) (Status, error) {
	unitInstalled, err := host.known(name)
	if err != nil {
		return Status{}, err
	}
	status := Status{
		Name:        name,
		Installed:   unitInstalled,
		UnitPath:    host.Manager.UnitPath(name),
		EnvPath:     host.EnvPath(name),
		EnvPresent:  pathExists(host.EnvPath(name)),
		State:       "not installed",
		LogLocation: host.Manager.LogLocation(name),
		Note:        SerialAdmissionNote,
	}
	latest, reported := readMarkerFile(filepath.Join(host.ServiceDir(name), statusFileName))
	if reported && latest.Phase == PhaseExited {
		status.Phase, status.LastExitReason = string(latest.Phase), latest.Reason
	}
	if !unitInstalled {
		return status, nil
	}
	state, err := host.Manager.State(ctx, name)
	if err != nil {
		status.State = "unknown: " + err.Error()
		return status, nil
	}
	status.Active, status.PID, status.State, status.LastExit = state.Active, state.PID, state.Detail, state.LastExit
	if reported && state.PID > 0 && latest.PID == state.PID {
		status.Phase = string(latest.Phase)
		status.Connected = latest.Phase == PhaseReady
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
