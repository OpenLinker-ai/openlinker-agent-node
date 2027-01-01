//go:build darwin || linux

package providerprocess

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

const leavesAProgram = "echo started; (while echo .; do sleep 0.05; done >&3 2>/dev/null) & "

func startShell(t *testing.T, ctx context.Context, script string, configure func(*exec.Cmd)) (*Client, *exec.Cmd, heldPipe) {
	t.Helper()
	pipe, writer := holdPipe(t)
	command := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	command.ExtraFiles = []*os.File{writer}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	configure(command)
	client, err := Start(command)
	if err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	t.Cleanup(func() { _ = errors.Join(command.Process.Kill(), command.Wait()) })
	if strings.Contains(script, "echo started") {
		if _, err := io.ReadFull(output, make([]byte, len("started\n"))); err != nil {
			t.Fatal(err)
		}
	}
	return client, command, pipe
}

func (pipe heldPipe) requireActivity(t *testing.T, program string) {
	t.Helper()
	for range 3 {
		time.Sleep(200 * time.Millisecond)
		_ = pipe.reader.SetReadDeadline(time.Now().Add(startLimit))
		if _, err := pipe.reader.Read(make([]byte, 4096)); err != nil {
			t.Fatalf("%s does not work anymore: %v", program, err)
		}
	}
}

func reserved(command *exec.Cmd) bool { return syscall.Kill(command.Process.Pid, 0) == nil }

func watchCancel(command *exec.Cmd, canceled func()) {
	end := command.Cancel
	command.Cancel = func() error {
		canceled()
		return end()
	}
}

func TestAClientThatIsGoneNeverEndsAnotherProgramWithItsNumber(t *testing.T) {
	_, stranger, working := startShell(t, context.Background(), leavesAProgram+"wait", ConfigureTree)
	for name, wait := range map[string]func(*Client) error{"waited for": (*Client).Wait, "waited for with its group": (*Client).WaitAndEndGroup} {
		t.Run(name, func(t *testing.T) {
			client, command, _ := startShell(t, context.Background(), "exit 0", ConfigureTree)
			if err := wait(client); err != nil {
				t.Fatal(err)
			}
			command.Process.Pid = stranger.Process.Pid
			for name, cancel := range map[string]func() error{"the client": client.Cancel, "its command": command.Cancel} {
				if err := cancel(); !errors.Is(err, os.ErrProcessDone) {
					t.Errorf("canceling %s: %v", name, err)
				}
			}
			again := make(chan error, 1)
			go func() { again <- wait(client) }()
			select {
			case err := <-again:
				if err == nil {
					t.Error("the end of the client was reported twice")
				}
			case <-time.After(startLimit):
				t.Error("somebody waits for the end of another program")
			}
			working.requireActivity(t, "another program that Node started")
		})
	}
}

func TestTheNumberOfAClientIsNotUsedOnceItsExitWasSeen(t *testing.T) {
	client, _, _ := startShell(t, context.Background(), "echo started; exec sleep 60", ConfigureTree)
	client.giveNumberBack(true, false)
	if err := client.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("whatever has the number now was canceled: %v", err)
	}
}

func TestWhatAClientLeavesInItsGroupEndsBeforeItsNumberIsGivenBack(t *testing.T) {
	for script, code := range map[string]int{"exit 0": 0, "exit 3": 3, "kill -KILL $$": -1} {
		for name, configure := range map[string]func(*exec.Cmd){"group": Configure, "tree": ConfigureTree} {
			t.Run(name+" "+script, func(t *testing.T) {
				t.Parallel()
				ends := 0
				client, command, pipe := startShell(t, context.Background(), leavesAProgram+script, func(command *exec.Cmd) {
					configure(command)
					watchCancel(command, func() {
						ends++
						if !reserved(command) {
							t.Error("the group was ended after the number of the client was given back")
						}
					})
				})
				err := client.WaitAndEndGroup()
				if command.ProcessState == nil || command.ProcessState.ExitCode() != code || (err == nil) != (code == 0) {
					t.Fatalf("the end of the client was reported as %v %v", command.ProcessState, err)
				}
				if ends != 1 || !pipe.released(time.Second) {
					t.Fatalf("after %d attempts a program of the client is still running", ends)
				}
			})
		}
	}
}

func TestWhatAClientLeavesInItsGroupGoesOnUnlessItIsToBeEnded(t *testing.T) {
	client, _, pipe := startShell(t, context.Background(), leavesAProgram+"exit 0", func(command *exec.Cmd) {
		Configure(command)
		watchCancel(command, func() { t.Error("a client that ended normally was canceled") })
	})
	if err := client.Wait(); err != nil {
		t.Fatal(err)
	}
	pipe.requireActivity(t, "a program that may go on")
}

func TestAClientThatIsOnlyStoppedHasNotExited(t *testing.T) {
	client, command, _ := startShell(t, context.Background(), "echo started; exec sleep 60", ConfigureTree)
	ended := make(chan error, 1)
	go func() { ended <- client.WaitAndEndGroup() }()
	if err := command.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		t.Fatalf("a stopped client was taken for ended: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := client.Cancel(); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err == nil {
		t.Fatal("a canceled client reported success")
	}
}

func hideExits(t *testing.T) {
	t.Helper()
	previous := observeExit
	t.Cleanup(func() { observeExit = previous })
	observeExit = func(*os.Process) bool { return false }
}

func TestAClientCanBeCanceledAtAnyMoment(t *testing.T) {
	for _, observed := range []bool{true, false} {
		for _, script := range []string{"exit 0", "echo started; exec sleep 60"} {
			t.Run(fmt.Sprintf("its exit is observed %t %s", observed, script), func(t *testing.T) {
				if !observed {
					hideExits(t)
				}
				for attempt := range 40 {
					ctx, cancel := context.WithCancel(context.Background())
					client, command, pipe := startShell(t, ctx, script, func(command *exec.Cmd) {
						ConfigureTree(command)
						watchCancel(command, func() {
							if !reserved(command) {
								t.Error("the number of the client was used after it was given back")
							}
						})
					})
					canceled := make(chan struct{})
					go func() {
						defer close(canceled)
						time.Sleep(time.Duration(attempt) * 100 * time.Microsecond)
						cancel()
						_ = client.Cancel()
					}()
					err := client.WaitAndEndGroup()
					<-canceled
					if command.ProcessState == nil || script != "exit 0" && err == nil {
						t.Fatalf("attempt %d: %v %v", attempt, command.ProcessState, err)
					}
					if !pipe.released(time.Second) {
						t.Fatalf("attempt %d: the client is still running", attempt)
					}
				}
			})
		}
	}
}

func TestAClientWhoseExitCannotBeObservedIsStillCollected(t *testing.T) {
	hideExits(t)
	_, stranger, working := startShell(t, context.Background(), leavesAProgram+"wait", ConfigureTree)
	client, command, _ := startShell(t, context.Background(), "exit 3", ConfigureTree)
	var exit *exec.ExitError
	if err := client.WaitAndEndGroup(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("the end of the client was reported as %v", err)
	}
	command.Process.Pid = stranger.Process.Pid
	if err := client.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("a client that is gone was canceled: %v", err)
	}
	working.requireActivity(t, "another program that Node started")
}

func TestAClientThatWasCollectedUnseenIsNotEndedByItsNumber(t *testing.T) {
	hideExits(t)
	held, release, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	command := exec.CommandContext(context.Background(), "/bin/sh", "-c", "cat <&3 & exit 0")
	command.ExtraFiles, command.Stderr = []*os.File{held}, &strings.Builder{}
	byNumber := 0
	command.Cancel = func() error { byNumber++; return nil }
	client, err := Start(command)
	if err = errors.Join(err, held.Close()); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- client.WaitAndEndGroup() }()
	for deadline := time.Now().Add(startLimit); reserved(command); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the client was not collected")
		}
	}
	select {
	case err := <-ended:
		t.Fatalf("nothing held the end of the client back: %v", err)
	default:
	}
	if err := client.Cancel(); !errors.Is(err, os.ErrProcessDone) || byNumber != 0 {
		t.Errorf("a client that was collected was ended %d times by its number: %v", byNumber, err)
	}
	if err := errors.Join(release.Close(), <-ended); err != nil {
		t.Errorf("the end of the client was reported as %v", err)
	}
}

func TestAClientWhoseExitIsNotSeenCanStillBeCanceled(t *testing.T) {
	hideExits(t)
	client, command, pipe := startShell(t, context.Background(), "echo started; exec sleep 60", func(command *exec.Cmd) {
		command.Cancel = func() error { return nil }
	})
	ended := make(chan error, 1)
	go func() { ended <- client.WaitAndEndGroup() }()
	for deadline := time.Now().Add(startLimit); ; {
		if err := client.Cancel(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Fatal(err)
		}
		select {
		case err := <-ended:
			if err == nil || command.ProcessState.ExitCode() != -1 || !pipe.released(time.Second) {
				t.Fatalf("the canceled client was reported as %v", err)
			}
			return
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the canceled client is still running")
		}
	}
}

func TestAClientReportsWhatItsCommandReports(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client, _, _ := startShell(t, ctx, "echo started; exec sleep 60", Configure)
	cancel()
	var exit *exec.ExitError
	if err := client.Wait(); !errors.As(err, &exit) || exit.ExitCode() != -1 {
		t.Fatalf("a canceled client was reported as %v", err)
	}
	if err := client.Wait(); err == nil {
		t.Fatal("a client was collected twice")
	}
	for name, command := range map[string]*exec.Cmd{
		"a missing program":        exec.CommandContext(context.Background(), "/missing/program"),
		"an order that is over":    exec.CommandContext(ctx, "/bin/sleep", "60"),
		"a command without Cancel": exec.Command("/missing/program"),
	} {
		if client, err := Start(command); err == nil || client != nil {
			t.Errorf("%s was started: %v", name, err)
		}
	}
}

func TestACommandWithoutItsOwnWayToEndIsOnlyCollected(t *testing.T) {
	client, err := Start(exec.Command("/bin/sh", "-c", "exit 0"))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.WaitAndEndGroup(); err != nil {
		t.Fatal(err)
	}
	if err := client.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatal(err)
	}
}

func TestTheExitOfAProgramIsSeenWhileItsNumberIsReserved(t *testing.T) {
	for _, delay := range []time.Duration{0, 300 * time.Millisecond} {
		t.Run(fmt.Sprintf("looked at after %s", delay), func(t *testing.T) {
			command := exec.Command("/bin/sleep", "0.1")
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(delay)
			began := time.Now()
			if !observeExit(command.Process) {
				t.Fatal("the exit could not be observed")
			}
			if elapsed := time.Since(began); elapsed > 5*time.Second {
				t.Errorf("the exit was seen after %s", elapsed)
			}
			if !reserved(command) {
				t.Error("the number was given back by looking at it")
			}
			if err := command.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
