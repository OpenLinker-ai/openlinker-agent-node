package codexturn

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
)

func startedFixture(t *testing.T, started func(*exec.Cmd, *os.Process) (func() error, error)) (Config, func() (*exec.Cmd, int)) {
	t.Helper()
	workspace := t.TempDir()
	bin := filepath.Join(workspace, "codex")
	providertest.WriteCodexRPCFixture(t, bin, "ephemeral")
	var command *exec.Cmd
	cleanups := 0
	return Config{Sandbox: "read-only", Prompt: "task", Prepare: func(ctx context.Context) (PreparedCommand, error) {
		command = exec.CommandContext(ctx, bin)
		command.Dir = workspace
		command.Env = os.Environ()
		return PreparedCommand{Command: command, Workspace: workspace, Cleanup: func() { cleanups++ }, Started: func(process *os.Process) (func() error, error) {
			return started(command, process)
		}}, nil
	}}, func() (*exec.Cmd, int) { return command, cleanups }
}

func TestStartedHookBracketsTheProcessLifetime(t *testing.T) {
	order := []string{}
	config, state := startedFixture(t, func(command *exec.Cmd, process *os.Process) (func() error, error) {
		if process == nil || process.Pid <= 0 || command.ProcessState != nil {
			t.Error("hook did not observe a running process")
		}
		order = append(order, "started")
		return func() error {
			if command.ProcessState == nil {
				t.Error("process was not reaped before the finish hook")
			}
			order = append(order, "finished")
			return nil
		}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, answer, err := Run(ctx, config); err != nil || answer != "final answer" {
		t.Fatalf("turn failed: %v %q", err, answer)
	}
	if _, cleanups := state(); cleanups != 1 || len(order) != 2 || order[0] != "started" || order[1] != "finished" {
		t.Fatalf("hook order=%v cleanups=%d", order, cleanups)
	}
}

func TestStartedHookFailureStopsTheProcess(t *testing.T) {
	refused, leftover := errors.New("process refused by its owner"), errors.New("leftover process")
	for name, finish := range map[string]func() error{
		"nothing to finish": nil,
		"finished":          func() error { return nil },
		"not finished":      func() error { return leftover },
	} {
		t.Run(name, func(t *testing.T) {
			var command *exec.Cmd
			finished := 0
			config, state := startedFixture(t, func(running *exec.Cmd, _ *os.Process) (func() error, error) {
				command = running
				if finish == nil {
					return nil, refused
				}
				return func() error {
					finished++
					if command.ProcessState == nil {
						t.Error("process was not reaped before the finish hook")
					}
					return finish()
				}, refused
			})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, answer, err := Run(ctx, config)
			if _, cleanups := state(); !errors.Is(err, refused) || answer != "" || cleanups != 1 || command.ProcessState == nil {
				t.Fatalf("refused process kept running: %v answer=%q cleanups=%d state=%v", err, answer, cleanups, command.ProcessState)
			}
			remains := name == "not finished"
			if (finished > 0) != (finish != nil) || errors.Is(err, ErrProcessCleanup) != remains || errors.Is(err, leftover) != remains {
				t.Fatalf("%d finish hooks, error %v", finished, err)
			}
		})
	}
}

func TestAClientWhoseProgramsCannotBeTrackedIsEndedAndCleanedUp(t *testing.T) {
	track := trackDescendants
	t.Cleanup(func() { trackDescendants = track })
	untracked, refused, leftover := errors.New("programs cannot be tracked"), errors.New("process refused by its owner"), errors.New("leftover process")
	trackDescendants = func(*os.Process) (func() error, error) { return nil, untracked }
	for name, test := range map[string]struct{ refused, remains error }{
		"nothing is left":           {},
		"something is left":         {remains: leftover},
		"it was refused as well":    {refused: refused},
		"nothing went as it should": {refused: refused, remains: leftover},
	} {
		t.Run(name, func(t *testing.T) {
			finished := 0
			config, state := startedFixture(t, func(command *exec.Cmd, _ *os.Process) (func() error, error) {
				return func() error {
					finished++
					if command.ProcessState == nil {
						t.Error("cleaned up before the client had ended")
					}
					return test.remains
				}, test.refused
			})
			prepare := config.Prepare
			config.Prepare = func(ctx context.Context) (PreparedCommand, error) {
				prepared, err := prepare(ctx)
				prepared.TrackNativeDescendants = true
				return prepared, err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, answer, err := Run(ctx, config)
			if command, cleanups := state(); !errors.Is(err, untracked) || answer != "" || finished == 0 || cleanups != 1 || command.ProcessState == nil {
				t.Errorf("%d finish hooks, %d cleanups, answer %q, error %v", finished, cleanups, answer, err)
			}
			if test.refused != nil && !errors.Is(err, test.refused) {
				t.Errorf("the refusal was lost: %v", err)
			}
			if remains := test.remains != nil; errors.Is(err, ErrProcessCleanup) != remains || errors.Is(err, leftover) != remains {
				t.Errorf("what is left was reported as %v", err)
			}
		})
	}
}

func TestARefusedProcessThatIgnoresTheEndOfItsInputIsStopped(t *testing.T) {
	refused := errors.New("process refused by its owner")
	config, state := startedFixture(t, func(*exec.Cmd, *os.Process) (func() error, error) { return nil, refused })
	prepare := config.Prepare
	config.Prepare = func(ctx context.Context) (PreparedCommand, error) {
		prepared, err := prepare(ctx)
		prepared.Command.Path, prepared.Command.Args = "/bin/sleep", []string{"/bin/sleep", "20"}
		return prepared, err
	}
	began := time.Now()
	_, _, err := Run(context.Background(), config)
	if command, _ := state(); !errors.Is(err, refused) || command.ProcessState == nil || time.Since(began) > 10*time.Second {
		t.Fatalf("a refused process ran for %s: %v", time.Since(began), err)
	}
}

func TestFinishHookFailureIsNeverHidden(t *testing.T) {
	leftover := errors.New("leftover process")
	for _, canceled := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		config, _ := startedFixture(t, func(*exec.Cmd, *os.Process) (func() error, error) {
			if canceled {
				cancel()
			}
			return func() error { return leftover }, nil
		})
		_, _, err := Run(ctx, config)
		cancel()
		if !errors.Is(err, ErrProcessCleanup) || !errors.Is(err, leftover) {
			t.Fatalf("canceled=%v lost the cleanup failure: %v", canceled, err)
		}
	}
}

func TestAnInterruptedClientIsCleanedUpTwice(t *testing.T) {
	for name, interrupt := range map[string]func(cancel context.CancelFunc, process *os.Process){
		"canceled": func(cancel context.CancelFunc, _ *os.Process) { cancel() },
		"crashed":  func(_ context.CancelFunc, process *os.Process) { _ = process.Kill() },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cleanups := 0
			config, _ := startedFixture(t, func(_ *exec.Cmd, process *os.Process) (func() error, error) {
				interrupt(cancel, process)
				return func() error {
					cleanups++
					return nil
				}, nil
			})
			if _, _, err := Run(ctx, config); err == nil || errors.Is(err, ErrProcessCleanup) || cleanups != 2 {
				t.Fatalf("%d cleanups, error %v", cleanups, err)
			}
		})
	}
}
