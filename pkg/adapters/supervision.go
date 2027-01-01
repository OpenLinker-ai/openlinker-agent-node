package adapters

import (
	"context"
	"errors"
	"os"
	"os/exec"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

var ErrSessionProcessesRemain = providerprocess.ErrSandboxCleanup

func IsCleanupFailure(err error) bool {
	return errors.Is(err, ErrSessionProcessesRemain) || errors.Is(err, codexturn.ErrProcessCleanup) || errors.Is(err, acpturn.ErrProcessCleanup)
}

func guardSession(ctx context.Context, config ProviderConfig) (context.Context, ProviderConfig, error) {
	if config.sandbox == nil {
		return ctx, config, nil
	}
	guarded, guard, err := config.sandbox.Guard(ctx)
	if err != nil {
		return ctx, config, err
	}
	config.guard = guard
	return guarded, config, nil
}

func settleSession(ctx context.Context, config ProviderConfig, result openlinker.RuntimeResult, err error) (openlinker.RuntimeResult, error) {
	config.guard.Stop()
	if err == nil {
		return result, nil
	}
	return resourceOutcome(context.Cause(ctx), err)
}

func resourceOutcome(cause, err error) (openlinker.RuntimeResult, error) {
	var limit *sessionsandbox.LimitError
	exceeded := errors.As(cause, &limit)
	if !exceeded && !errors.Is(cause, sessionsandbox.ErrUsageUnmeasured) {
		return openlinker.RuntimeResult{}, err
	}
	if IsCleanupFailure(err) {
		return openlinker.RuntimeResult{}, &supervisionError{cause: cause, cleanup: err}
	}
	if exceeded {
		return failedResult(codeResourceLimit, "The task was stopped because "+limit.Error()+"."), nil
	}
	return failedResult("RESOURCE_USAGE_UNAVAILABLE", "The task was stopped because the Agent host could not measure its resource use."), nil
}

type supervisionError struct{ cause, cleanup error }

func (failure *supervisionError) Error() string {
	return failure.cause.Error() + "; native process cleanup also failed"
}

func (failure *supervisionError) Is(target error) bool {
	return target != context.Canceled && errors.Is(failure.cleanup, target) || errors.Is(failure.cause, target)
}

func confirmSession(config ProviderConfig) error {
	if config.sandbox == nil {
		return nil
	}
	return config.sandbox.Confirm()
}

func sessionStarted(config ProviderConfig) func(*os.Process) (func() error, error) {
	if config.sandbox == nil {
		return nil
	}
	return func(process *os.Process) (func() error, error) {
		config.guard.Track(process)
		return config.sandbox.StopProcesses, config.sandbox.RecordClient(process)
	}
}

func runClient(command *exec.Cmd, config ProviderConfig) (runErr, cleanupErr error) {
	if err := confirmSession(config); err != nil {
		return nil, err
	}
	return runProviderProcess(command, sessionStarted(config))
}

func runProviderProcess(command *exec.Cmd, started func(*os.Process) (func() error, error)) (runErr, cleanupErr error) {
	client, err := providerprocess.Start(command)
	if err != nil {
		return err, nil
	}
	if started == nil {
		return client.Wait(), nil
	}
	finish, runErr := started(command.Process)
	if runErr != nil {
		_ = client.Cancel()
	}
	if exit := client.WaitAndEndGroup(); runErr == nil {
		runErr = exit
	}
	return runErr, providerprocess.StopAfterExit(command.ProcessState, finish)
}
