//go:build darwin || linux

package codexturn

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
)

func TestWhatCodexLeavesInItsGroupEndsBeforeItsNumberIsGivenBack(t *testing.T) {
	refused := errors.New("refused by its owner")
	for name, test := range map[string]struct {
		rest string
		want error
	}{
		"it answered":                    {rest: `exec "$0"`},
		"it was refused after its end":   {rest: "exit 0", want: refused},
		"it was refused after its crash": {rest: "kill -KILL $$", want: refused},
	} {
		t.Run(name, func(t *testing.T) {
			left := providertest.LeaveProgram(t)
			config, _ := startedFixture(t, func(*exec.Cmd, *os.Process) (func() error, error) {
				if test.want != nil {
					left.WaitForClient()
				}
				return nil, test.want
			})
			prepare := config.Prepare
			config.Prepare = func(context.Context) (PreparedCommand, error) {
				prepared, err := prepare(context.Background())
				prepared.Command.Path, prepared.Command.Args = "/bin/sh", []string{"/bin/sh", "-c", left.Script + test.rest, prepared.Command.Path}
				providerprocess.Configure(prepared.Command)
				return prepared, err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, _, err := Run(ctx, config); !errors.Is(err, test.want) || test.want == nil && err != nil {
				t.Fatalf("the turn ended with %v", err)
			}
			if left.Runs(time.Second) {
				t.Fatal("a program of Codex is still running")
			}
		})
	}
}

func TestAnotherProgramWithTheNumberOfCodexIsNeverEnded(t *testing.T) {
	refused := errors.New("refused by its owner")
	for name, test := range map[string]struct {
		started func(cancel context.CancelFunc, process *os.Process) error
		want    error
	}{
		"it answered": {started: func(context.CancelFunc, *os.Process) error { return nil }},
		"it was canceled": {want: context.Canceled, started: func(cancel context.CancelFunc, _ *os.Process) error {
			cancel()
			return nil
		}},
		"it was refused": {want: refused, started: func(context.CancelFunc, *os.Process) error { return refused }},
	} {
		t.Run(name, func(t *testing.T) {
			for range 5 {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				config, _ := startedFixture(t, func(_ *exec.Cmd, process *os.Process) (func() error, error) {
					return func() error { return nil }, test.started(cancel, process)
				})
				prepare, intact := config.Prepare, func() bool { return false }
				config.Prepare = func(ctx context.Context) (PreparedCommand, error) {
					prepared, err := prepare(ctx)
					providerprocess.ConfigureTree(prepared.Command)
					intact = providertest.ReuseClientNumber(t, prepared.Command)
					return prepared, err
				}
				_, _, err := Run(ctx, config)
				cancel()
				if !errors.Is(err, test.want) || test.want == nil && err != nil {
					t.Fatalf("the turn ended with %v", err)
				}
				if !intact() {
					t.Fatal("a program that got the number of Codex was ended in its place")
				}
			}
		})
	}
}
