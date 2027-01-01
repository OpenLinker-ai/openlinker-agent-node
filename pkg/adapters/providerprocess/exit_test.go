package providerprocess

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

const clientSetting = "OPENLINKER_TEST_CLIENT"

func TestClientHelperProcess(*testing.T) {
	if os.Getenv(clientSetting) == "" {
		return
	}
	_, _ = os.Stdout.WriteString("started\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(3)
}

func startHelper(t *testing.T) (client *Client, command *exec.Cmd, finish io.Closer, canceled *int) {
	t.Helper()
	command, canceled = exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestClientHelperProcess$"), new(int)
	command.Env = append(os.Environ(), clientSetting+"=1")
	command.Cancel = func() error {
		*canceled++
		return command.Process.Kill()
	}
	finish, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if client, err = Start(command); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = errors.Join(finish.Close(), command.Process.Kill(), command.Wait()) })
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil {
		t.Fatalf("the client did not start: %q %v", line, err)
	}
	return client, command, finish, canceled
}

func TestTheExitOfAClientIsSeenOnThisSystem(t *testing.T) {
	_, command, finish, _ := startHelper(t)
	seen := make(chan bool, 1)
	go func() { seen <- observeExit(command.Process) }()
	select {
	case exited := <-seen:
		t.Fatalf("a client that is still running was seen as %t", exited)
	case <-time.After(300 * time.Millisecond):
	}
	if err := finish.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case exited := <-seen:
		if !exited {
			t.Fatal("the exit could not be observed")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the exit was not seen")
	}
	var exit *exec.ExitError
	if err := command.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("the client was reported as %v after its exit had been seen", err)
	}
}

func TestAClientIsCanceledOnlyUntilItIsCollected(t *testing.T) {
	client, _, finish, canceled := startHelper(t)
	if err := finish.Close(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := client.WaitAndEndGroup(); !errors.As(err, &exit) || exit.ExitCode() != 3 || *canceled != 1 {
		t.Fatalf("after %d attempts to end its group the client was reported as %v", *canceled, err)
	}
	if err := client.Cancel(); !errors.Is(err, os.ErrProcessDone) || *canceled != 1 {
		t.Fatalf("a client that is gone was canceled: %d %v", *canceled, err)
	}
}

func TestARunningClientIsEndedWhenItIsCanceled(t *testing.T) {
	client, command, _, canceled := startHelper(t)
	if err := client.Cancel(); err != nil || *canceled != 1 {
		t.Fatalf("the client was canceled %d times: %v", *canceled, err)
	}
	var exit *exec.ExitError
	if err := client.Wait(); !errors.As(err, &exit) || command.ProcessState == nil || *canceled != 1 {
		t.Fatalf("the canceled client was reported as %v after %d attempts", err, *canceled)
	}
}
