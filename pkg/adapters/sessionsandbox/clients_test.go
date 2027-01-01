//go:build darwin || linux

package sessionsandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

type testClient struct {
	process *os.Process
	ended   chan struct{}
}

func startTestClient(t *testing.T) testClient {
	t.Helper()
	command := exec.Command("/bin/sleep", "60")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	client := testClient{process: command.Process, ended: make(chan struct{})}
	go func() {
		defer close(client.ended)
		_ = command.Wait()
	}()
	t.Cleanup(func() {
		_ = client.process.Kill()
		<-client.ended
	})
	return client
}

func (client testClient) hasEnded() bool {
	select {
	case <-client.ended:
		return true
	case <-time.After(100 * time.Millisecond):
		return false
	}
}

func sessionOfAKilledNode(t *testing.T, c Config, scope string) (testClient, string) {
	t.Helper()
	session, err := OpenClient(context.Background(), c, scope)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.removeTemporaryFiles() })
	client := startTestClient(t)
	if err := errors.Join(session.RecordClient(client.process), session.lock.Release()); err != nil {
		t.Fatal(err)
	}
	return client, session.control
}

func replaceSweep(t *testing.T, sweep func(scope providerprocess.SandboxScope) (int, error)) {
	t.Helper()
	previous := terminateSandboxed
	t.Cleanup(func() { terminateSandboxed = previous })
	terminateSandboxed = func(_ context.Context, scope providerprocess.SandboxScope) (int, error) { return sweep(scope) }
}

func TestTheNextOrderEndsTheClientOfAKilledNode(t *testing.T) {
	c := configForTest(t)
	client, control := sessionOfAKilledNode(t, c, "conversation")
	replaceSweep(t, func(providerprocess.SandboxScope) (int, error) {
		if !client.hasEnded() {
			t.Error("the client could still start commands while its commands were being stopped")
		}
		return 0, nil
	})
	session, err := OpenClient(context.Background(), c, "conversation")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if !client.hasEnded() || exists(filepath.Join(control, clientRecordName)) {
		t.Fatal("the session was handed out together with the client of the killed Node")
	}
}

func TestAClientStaysRecordedUntilNothingOfItRuns(t *testing.T) {
	c := configForTest(t)
	session, err := OpenClient(context.Background(), c, "conversation")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	record := filepath.Join(session.control, clientRecordName)
	client := startTestClient(t)
	if err := session.RecordClient(client.process); err != nil || !exists(record) {
		t.Fatalf("the client was not recorded: %v", err)
	}
	if info, err := os.Stat(record); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("others may read the record: %v %v", info, err)
	}
	failure := providerprocess.ErrSandboxCleanup
	replaceSweep(t, func(providerprocess.SandboxScope) (int, error) { return 0, failure })
	if err := session.StopProcesses(); !errors.Is(err, failure) || !exists(record) {
		t.Fatalf("a failed cleanup was forgotten: %v", err)
	}
	failure = nil
	if err := session.StopProcesses(); err != nil || exists(record) || !client.hasEnded() {
		t.Fatalf("the finished cleanup is still pending: %v", err)
	}
}

func TestAClientThatEndedAtOnceNeedsNoRecord(t *testing.T) {
	session, err := OpenClient(context.Background(), configForTest(t), "conversation")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client := startTestClient(t)
	_ = client.process.Kill()
	<-client.ended
	if err := session.RecordClient(client.process); err != nil || exists(filepath.Join(session.control, clientRecordName)) {
		t.Fatalf("an ended client was recorded: %v", err)
	}
}

func TestAClientThatCannotBeRecordedIsAnError(t *testing.T) {
	session, err := OpenClient(context.Background(), configForTest(t), "conversation")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client := startTestClient(t)
	if err := os.Mkdir(filepath.Join(session.control, clientRecordName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := session.RecordClient(client.process); err == nil {
		t.Fatal("a client that Node could not find again was accepted")
	}
}

func TestLeftoversOfAKilledNodeAreStopped(t *testing.T) {
	c := configForTest(t)
	var swept []string
	replaceSweep(t, func(scope providerprocess.SandboxScope) (int, error) {
		swept = append(swept, filepath.Dir(scope.Hidden))
		return 0, nil
	})
	first, firstControl := sessionOfAKilledNode(t, c, "first")
	second, secondControl := sessionOfAKilledNode(t, c, "second")
	idle, _ := retainedSession(t, c, "idle")
	busy, err := OpenClient(context.Background(), c, "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	working := startTestClient(t)
	if err := busy.RecordClient(working.process); err != nil {
		t.Fatal(err)
	}
	broken, _ := retainedSession(t, c, "broken")
	if err := os.WriteFile(filepath.Join(broken, clientRecordName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	stranger := filepath.Join(c.Root, "not-a-session")
	if err := errors.Join(os.Mkdir(stranger, 0o700), os.WriteFile(filepath.Join(stranger, clientRecordName), []byte("{}"), 0o600)); err != nil {
		t.Fatal(err)
	}
	swept = nil
	stopped, err := StopLeftovers(context.Background(), c)
	if err != nil || stopped != 2 {
		t.Fatalf("stopped the leftovers of %d sessions: %v", stopped, err)
	}
	if !first.hasEnded() || !second.hasEnded() || working.hasEnded() {
		t.Fatalf("ended: %v %v, still in use by another Node: %v", first.hasEnded(), second.hasEnded(), working.hasEnded())
	}
	want := []string{firstControl, secondControl, broken}
	slices.Sort(want)
	slices.Sort(swept)
	if !slices.Equal(swept, want) || slices.Contains(swept, idle) {
		t.Fatalf("looked for commands in %q instead of %q", swept, want)
	}
	for _, control := range want {
		if exists(filepath.Join(control, clientRecordName)) {
			t.Errorf("%s is still marked as unfinished", control)
		}
	}
	if !exists(filepath.Join(stranger, clientRecordName)) || !exists(filepath.Join(busy.control, clientRecordName)) {
		t.Error("changed a directory that is not a free session")
	}
	if stopped, err := StopLeftovers(context.Background(), c); err != nil || stopped != 0 {
		t.Fatalf("the second look stopped the leftovers of %d sessions: %v", stopped, err)
	}
}

func TestLeftoversThatOnlyRemainAsCommandsAreCounted(t *testing.T) {
	c := configForTest(t)
	client, _ := sessionOfAKilledNode(t, c, "conversation")
	_ = client.process.Kill()
	<-client.ended
	replaceSweep(t, func(providerprocess.SandboxScope) (int, error) { return 3, nil })
	if stopped, err := StopLeftovers(context.Background(), c); err != nil || stopped != 1 {
		t.Fatalf("stopped the leftovers of %d sessions: %v", stopped, err)
	}
}

func TestOneSessionThatCannotBeCleanedDoesNotHideTheOthers(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	c := configForTest(t)
	clients, controls := []testClient{}, []string{}
	for _, scope := range []string{"first", "second", "third"} {
		client, control := sessionOfAKilledNode(t, c, scope)
		clients, controls = append(clients, client), append(controls, control)
	}
	replaceSweep(t, func(scope providerprocess.SandboxScope) (int, error) {
		if filepath.Dir(scope.Hidden) == controls[1] {
			return 0, providerprocess.ErrSandboxCleanup
		}
		return 0, nil
	})
	stopped, err := StopLeftovers(context.Background(), c)
	if !errors.Is(err, providerprocess.ErrSandboxCleanup) || stopped != 2 {
		t.Fatalf("stopped the leftovers of %d sessions: %v", stopped, err)
	}
	for index, control := range controls {
		if marked := exists(filepath.Join(control, clientRecordName)); !clients[index].hasEnded() || marked != (index == 1) {
			t.Errorf("session %d: ended %v, still marked %v", index, clients[index].hasEnded(), marked)
		}
	}
	lock, err := appfiles.AcquireLock(filepath.Join(controls[1], lockName))
	if err != nil {
		t.Fatalf("the failed session stayed locked: %v", err)
	}
	_ = lock.Release()
}

func TestLookingForLeftoversWithoutStoredSessions(t *testing.T) {
	c := configForTest(t)
	replaceSweep(t, func(providerprocess.SandboxScope) (int, error) { return 0, errors.New("nothing to look at") })
	for name, config := range map[string]Config{"without isolation": {}, "before the first order": c} {
		if stopped, err := StopLeftovers(context.Background(), config); err != nil || stopped != 0 {
			t.Errorf("%s: %d %v", name, stopped, err)
		}
	}
	if exists(c.Root) {
		t.Error("looking for leftovers created the session root")
	}
	invalid := c
	invalid.Root = "relative"
	if _, err := StopLeftovers(context.Background(), invalid); err == nil {
		t.Error("an invalid session root was accepted")
	}
}

func TestLookingForLeftoversEndsWithTheNode(t *testing.T) {
	c := configForTest(t)
	client, control := sessionOfAKilledNode(t, c, "conversation")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if stopped, err := StopLeftovers(ctx, c); !errors.Is(err, context.Canceled) || stopped != 0 || client.hasEnded() || !exists(filepath.Join(control, clientRecordName)) {
		t.Fatalf("%d %v", stopped, err)
	}
}
