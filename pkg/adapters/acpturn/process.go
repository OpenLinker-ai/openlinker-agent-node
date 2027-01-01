package acpturn

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acprpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/provideroutput"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const (
	cancelGrace          = 2 * time.Second
	closeGrace           = 2 * time.Second
	exitGrace            = 2 * time.Second
	interruptedExitGrace = 500 * time.Millisecond
	drainGrace           = 500 * time.Millisecond
)

var trackDescendants, recordProcess = providerprocess.TrackDescendants, providerprocess.RecordProcess

type Process struct {
	Command          *exec.Cmd
	TrackDescendants bool
	Started          func(*os.Process) (func() error, error)
	Cleanup          func() error
}

type agentProcess struct {
	client   *acprpc.Client
	stdin    io.Closer
	stderr   *provideroutput.Tail
	exited   chan struct{}
	finish   []func() error
	identity providerprocess.ProcessRecord
	started  []providerprocess.ProcessRecord
}

func startAgent(prepared Process, stop context.CancelFunc, handler acprpc.Handler) (*agentProcess, error) {
	command := prepared.Command
	if command == nil || command.Cancel == nil {
		return nil, errors.New("the agent command must be created with the process context")
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, output, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	agent := &agentProcess{stdin: stdin, stderr: &provideroutput.Tail{}, exited: make(chan struct{})}
	command.Stdout, command.Stderr = output, agent.stderr
	process, err := providerprocess.Start(command)
	_ = output.Close()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	if err := agent.adopt(prepared); err != nil {
		stop()
		_ = process.WaitAndEndGroup()
		_ = stdout.Close()
		return nil, errors.Join(err, agent.settle())
	}
	agent.client = acprpc.New(stdin, stdout, handler, func() {
		stop()
		_ = stdin.Close()
		_ = stdout.Close()
	})
	go func() {
		_ = process.WaitAndEndGroup()
		close(agent.exited)
		select {
		case <-agent.client.Done():
		case <-time.After(drainGrace):
			_ = stdout.Close()
		}
	}()
	return agent, nil
}

func (agent *agentProcess) adopt(prepared Process) error {
	var refused error
	if prepared.TrackDescendants {
		refused = agent.track(prepared.Command.Process)
	}
	if prepared.Started != nil {
		finish, err := prepared.Started(prepared.Command.Process)
		if finish != nil {
			agent.finish = append(agent.finish, finish)
		}
		refused = errors.Join(refused, err)
	}
	return refused
}

func (agent *agentProcess) track(process *os.Process) error {
	finish, err := trackDescendants(process)
	if err != nil {
		return err
	}
	agent.finish = append(agent.finish, finish)
	agent.identity, err = recordProcess(process.Pid)
	if errors.Is(err, providerprocess.ErrProcessEnded) || errors.Is(err, providerprocess.ErrSandboxCheckUnavailable) {
		return nil
	}
	return err
}

func (agent *agentProcess) rememberPrograms() {
	if agent.identity.PID == 0 {
		return
	}
	started, err := providerprocess.RecordDescendants(agent.identity)
	agent.started = append(agent.started, started...)
	if err != nil {
		agent.finish = append(agent.finish, func() error { return err })
	}
}

func (agent *agentProcess) settle() error {
	var failures error
	for _, finish := range agent.finish {
		failures = errors.Join(failures, incomplete(finish()))
	}
	for _, program := range agent.started {
		_, err := providerprocess.TerminateRecorded(program)
		failures = errors.Join(failures, incomplete(err))
	}
	return failures
}

func incomplete(err error) error {
	if err == nil {
		return nil
	}
	return errors.Join(ErrProcessCleanup, err)
}

func (agent *agentProcess) stop(grace time.Duration) error {
	agent.rememberPrograms()
	_ = agent.stdin.Close()
	select {
	case <-agent.exited:
		<-agent.client.Done()
	case <-agent.client.Done():
	case <-time.After(grace):
	}
	agent.client.Close()
	<-agent.exited
	return agent.settle()
}
