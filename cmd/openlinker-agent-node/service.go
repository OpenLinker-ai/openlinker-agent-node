package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/internal/agentnode"
	"github.com/OpenLinker-ai/openlinker-agent-node/internal/servicehost"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const serviceUsage = "usage: openlinker-agent-node service install --name <name> --env-file <file> | service run --name <name> | service status [--name <name>] [--json] | service restart --name <name> | service uninstall --name <name> [--purge-env]"

const (
	serviceStopMargin  = 10 * time.Second
	nodeVariablePrefix = "OPENLINKER_"
)

type serviceArguments struct {
	command  string
	name     string
	envFile  string
	json     bool
	purgeEnv bool
}

func parseServiceArguments(args []string) (serviceArguments, error) {
	usage := errors.New(serviceUsage)
	if len(args) == 0 {
		return serviceArguments{}, usage
	}
	parsed := serviceArguments{command: args[0]}
	valueFlags := map[string]*string{}
	switchFlags := map[string]*bool{}
	nameRequired := true
	switch parsed.command {
	case "install":
		valueFlags["--name"], valueFlags["--env-file"] = &parsed.name, &parsed.envFile
	case "run", "restart":
		valueFlags["--name"] = &parsed.name
	case "status":
		valueFlags["--name"], switchFlags["--json"] = &parsed.name, &parsed.json
		nameRequired = false
	case "uninstall":
		valueFlags["--name"], switchFlags["--purge-env"] = &parsed.name, &parsed.purgeEnv
	default:
		return serviceArguments{}, usage
	}
	seen := map[string]bool{}
	for index := 1; index < len(args); index++ {
		flag := args[index]
		if seen[flag] {
			return serviceArguments{}, usage
		}
		seen[flag] = true
		if target, ok := switchFlags[flag]; ok {
			*target = true
			continue
		}
		target, ok := valueFlags[flag]
		if !ok || index+1 >= len(args) || args[index+1] == "" {
			return serviceArguments{}, usage
		}
		index++
		*target = args[index]
	}
	if nameRequired && !seen["--name"] || parsed.command == "install" && !seen["--env-file"] {
		return serviceArguments{}, usage
	}
	if seen["--name"] {
		if err := servicehost.ValidateName(parsed.name); err != nil {
			return serviceArguments{}, fmt.Errorf("%w; %s", err, serviceUsage)
		}
	}
	return parsed, nil
}

func configureServiceHost(host *servicehost.Host) {
	home := host.HomeDir
	host.DataDirKey = agentnode.DataDirEnvironment
	host.StopTimeout = agentnode.ProcessShutdownTimeout + serviceStopMargin
	host.Validate = func(environment servicehost.Environment) (servicehost.Settings, error) {
		node, err := agentnode.NewFromLookup(func(key string) string {
			if value, ok := environment.Lookup(key); ok {
				return value
			}
			if key == "HOME" {
				return home
			}
			return ""
		})
		if err != nil {
			return servicehost.Settings{}, err
		}
		return servicehost.Settings{DataDir: node.DataDir, Executable: node.AdapterExecutable()}, nil
	}
}

func serviceMain(args []string, stdout, stderr io.Writer) error {
	if _, err := parseServiceArguments(args); err != nil {
		return err
	}
	host, err := servicehost.New()
	if err != nil {
		return err
	}
	configureServiceHost(host)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serviceCommand(ctx, args, stdout, stderr, host)
}

func serviceCommand(ctx context.Context, args []string, stdout, stderr io.Writer, host *servicehost.Host) error {
	parsed, err := parseServiceArguments(args)
	if err != nil {
		return err
	}
	switch parsed.command {
	case "install":
		return serviceInstall(ctx, parsed, stdout, stderr, host)
	case "run":
		return serviceRunInstalled(host, parsed.name, log.New(stderr, "", log.LstdFlags))
	case "status":
		return serviceStatus(ctx, parsed, stdout, host)
	case "restart":
		if err := host.Restart(ctx, parsed.name); err != nil {
			return err
		}
		_, err := fmt.Fprintf(stdout, "service %s was restarted; check it with: openlinker-agent-node service status --name %s\n", parsed.name, parsed.name)
		return err
	default:
		return serviceUninstall(ctx, parsed, stdout, host)
	}
}

func serviceInstall(ctx context.Context, parsed serviceArguments, stdout, stderr io.Writer, host *servicehost.Host) error {
	report, err := host.Install(ctx, servicehost.InstallOptions{Name: parsed.name, EnvFile: parsed.envFile})
	for _, warning := range report.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", warning)
	}
	if err != nil {
		return err
	}
	headline := "service %s is installed and connected to the platform\n"
	if !report.Connected {
		headline = "service %s is installed and holds its data directory, but it has not connected to the platform yet; check it with: openlinker-agent-node service status --name %[1]s\n"
	}
	if _, err := fmt.Fprintf(stdout, headline, report.Name); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "unit:     %s\nenv file: %s\nlogs:     %s\nnote:     %s\n", report.UnitPath, report.EnvPath, report.LogLocation, servicehost.SerialAdmissionNote)
	return err
}

func serviceUninstall(ctx context.Context, parsed serviceArguments, stdout io.Writer, host *servicehost.Host) error {
	report, err := host.Uninstall(ctx, servicehost.UninstallOptions{Name: parsed.name, PurgeEnv: parsed.purgeEnv})
	if err != nil {
		return err
	}
	unit := "the service unit was already removed"
	if report.UnitRemoved {
		unit = "the service was stopped and its unit removed"
	}
	env := "kept " + report.EnvPath
	if parsed.purgeEnv {
		env = "no " + servicehost.EnvFileName + " was left to remove"
		if report.EnvRemoved {
			env = "removed " + report.EnvPath
		}
	}
	_, err = fmt.Fprintf(stdout, "service %s: %s; %s; the data directory was not touched\n", report.Name, unit, env)
	return err
}

func serviceStatus(ctx context.Context, parsed serviceArguments, stdout io.Writer, host *servicehost.Host) error {
	var statuses []servicehost.Status
	if parsed.name != "" {
		status, err := host.Status(ctx, parsed.name)
		if err != nil {
			return err
		}
		if parsed.json {
			return json.NewEncoder(stdout).Encode(status)
		}
		statuses = []servicehost.Status{status}
	} else {
		all, err := host.StatusAll(ctx)
		if err != nil {
			return err
		}
		if parsed.json {
			if all == nil {
				all = []servicehost.Status{}
			}
			return json.NewEncoder(stdout).Encode(all)
		}
		statuses = all
	}
	if len(statuses) == 0 {
		_, err := fmt.Fprintln(stdout, "no services are installed")
		return err
	}
	for _, status := range statuses {
		unit := "not installed"
		if status.Installed {
			unit = status.UnitPath
		}
		state := status.State
		if status.PID != 0 {
			state = fmt.Sprintf("%s (pid %d)", status.State, status.PID)
		}
		platform := "not connected"
		if status.Connected {
			platform = "connected"
		}
		exit := "none recorded"
		switch {
		case status.LastExit != "" && status.LastExitReason != "":
			exit = status.LastExit + ": " + status.LastExitReason
		case status.LastExit != "":
			exit = status.LastExit
		case status.LastExitReason != "":
			exit = status.LastExitReason
		}
		env := status.EnvPath
		if !status.EnvPresent {
			env += " (missing)"
		}
		if _, err := fmt.Fprintf(stdout, "service %s\n  unit:      %s\n  state:     %s\n  platform:  %s\n  last exit: %s\n  logs:      %s\n  env file:  %s\n",
			status.Name, unit, state, platform, exit, status.LogLocation, env); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(stdout, "note: %s\n", servicehost.SerialAdmissionNote)
	return err
}

func serviceRunInstalled(host *servicehost.Host, name string, logger *log.Logger) error {
	run, err := host.OpenRun(name)
	if err != nil {
		return err
	}
	fail := func(reason string, err error) error {
		run.Report(servicehost.PhaseExited, reason)
		return err
	}
	environment := run.Environment()
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, configured := environment.Lookup(key); configured || !strings.HasPrefix(key, nodeVariablePrefix) {
			continue
		}
		if err := os.Unsetenv(key); err != nil {
			return fail("the service environment could not be applied", fmt.Errorf("clear inherited %s: %v", key, err))
		}
	}
	for _, key := range environment.Keys() {
		value, _ := environment.Lookup(key)
		if err := os.Setenv(key, value); err != nil {
			return fail("the service environment could not be applied", fmt.Errorf("apply %s from %s: %v", key, servicehost.EnvFileName, err))
		}
	}
	run.Report(servicehost.PhaseStarting, "")
	node, err := agentnode.NewFromEnv()
	if err != nil {
		return fail("configuration: "+err.Error(), fmt.Errorf("openlinker agent node config: %v", err))
	}
	if err := servicehost.RequireAbsoluteDataDir(agentnode.DataDirEnvironment, node.DataDir); err != nil {
		return fail(err.Error(), err)
	}
	store, err := openlinker.OpenFileRuntimeStore(node.DataDir)
	if errors.Is(err, openlinker.ErrDataDirLocked) {
		return fail("the data directory is in use by another process", errors.New("openlinker agent node: the data directory is in use by another process"))
	}
	if err != nil {
		return fail("the data directory could not be opened: "+err.Error(), fmt.Errorf("openlinker agent node: open the data directory: %v", err))
	}
	run.Report(servicehost.PhaseLocked, "")
	node.Store = store
	node.OnReady = func() { run.Report(servicehost.PhaseReady, "") }
	node.Logger = logger

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	err = node.Serve(signals)
	var timeout *agentnode.ShutdownTimeoutError
	if errors.As(err, &timeout) {
		return fail("shutdown timed out: "+timeout.Err.Error(), fmt.Errorf("openlinker agent node shutdown timed out: %v", timeout.Err))
	}
	closeErr := store.Close()
	if err != nil {
		return fail("stopped: "+err.Error(), fmt.Errorf("openlinker agent node stopped: %v", err))
	}
	if closeErr != nil {
		return fail("stopped: "+closeErr.Error(), fmt.Errorf("openlinker agent node store close: %v", closeErr))
	}
	run.Report(servicehost.PhaseExited, "stopped")
	return nil
}
