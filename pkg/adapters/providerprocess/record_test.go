//go:build darwin || linux

package providerprocess

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestARecordedClientIsEndedWithEverythingItStarted(t *testing.T) {
	stranger := startDetached(t, "/")
	client := startClient(t, "2", 7)
	record := recorded(t, client.command.Process.Pid)
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var restored ProcessRecord
	if err := json.Unmarshal(raw, &restored); err != nil || restored != record {
		t.Fatalf("%s became %+v %v", raw, restored, err)
	}
	if ended, err := TerminateRecorded(restored); err != nil || !ended {
		t.Fatalf("ended: %v %v", ended, err)
	}
	if !client.pipe.released(time.Second) {
		t.Fatal("a program of the client is still running")
	}
	if !stranger.held() {
		t.Fatal("ended a program that the client did not start")
	}
	if ended, err := TerminateRecorded(restored); err != nil || ended {
		t.Fatalf("a client that is gone was ended again: %v %v", ended, err)
	}
}

func recorded(t *testing.T, pid int) ProcessRecord {
	t.Helper()
	record, err := RecordProcess(pid)
	if err != nil || record.PID != pid || record.Birth == 0 || (record.Boot != "") != (runtime.GOOS == "linux") {
		t.Fatalf("%+v %v", record, err)
	}
	return record
}

func TestARecordedClientIsEndedWithItsWholeGroup(t *testing.T) {
	pipe, writer := holdPipe(t)
	client := exec.CommandContext(context.Background(), "/bin/sh", "-c", "(sleep 60 &); echo started; exec sleep 60")
	client.ExtraFiles = []*os.File{writer}
	output, err := client.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	ConfigureTree(client)
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	t.Cleanup(func() {
		_ = client.Cancel()
		_ = client.Wait()
	})
	if _, err := io.ReadFull(output, make([]byte, len("started"))); err != nil {
		t.Fatal(err)
	}
	if ended, err := TerminateRecorded(recorded(t, client.Process.Pid)); err != nil || !ended {
		t.Fatalf("ended: %v %v", ended, err)
	}
	if !pipe.released(time.Second) {
		t.Fatal("a program in the group of the client is still running")
	}
}

func TestProgramsOfAClientCanBeEndedAfterItExited(t *testing.T) {
	stranger := startDetached(t, "/")
	client := startClient(t, "2", 7)
	record := recorded(t, client.command.Process.Pid)
	started, err := RecordDescendants(record)
	if err != nil || len(started) != 6 || slices.Contains(started, record) {
		t.Fatalf("%+v started %+v %v", record, started, err)
	}
	later := record
	later.Birth++
	if others, err := RecordDescendants(later); err != nil || len(others) != 0 {
		t.Fatalf("a program with the same number started %+v %v", others, err)
	}
	if err := client.command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = client.command.Wait()
	if !client.pipe.held() {
		t.Fatal("the programs of the client ended with it")
	}
	if none, err := RecordDescendants(record); err != nil || len(none) != 0 {
		t.Fatalf("a client that is gone started %+v %v", none, err)
	}
	for _, program := range started {
		if _, err := TerminateRecorded(program); err != nil {
			t.Fatal(err)
		}
	}
	if !client.pipe.released(time.Second) {
		t.Fatal("a program of the client is still running")
	}
	if !stranger.held() {
		t.Fatal("ended a program that the client did not start")
	}
}

func TestARecordOnlyMatchesTheProcessItWasMadeFor(t *testing.T) {
	client := startClient(t, "1", 3)
	record := recorded(t, client.command.Process.Pid)
	for name, change := range map[string]func(*ProcessRecord){
		"a later program with the same number":  func(record *ProcessRecord) { record.Birth++ },
		"a program from another start of Linux": func(record *ProcessRecord) { record.Boot += "x" },
		"an empty record":                       func(record *ProcessRecord) { *record = ProcessRecord{} },
		"the first program of the computer":     func(record *ProcessRecord) { record.PID = 1 },
		"every program":                         func(record *ProcessRecord) { record.PID = -1 },
		"this program":                          func(record *ProcessRecord) { *record = recorded(t, os.Getpid()) },
	} {
		changed := record
		change(&changed)
		if ended, err := TerminateRecorded(changed); err != nil || ended {
			t.Errorf("%s: %v %v", name, ended, err)
		}
	}
	if !client.pipe.held() {
		t.Fatal("ended a program that was not recorded")
	}
}

func TestAnEndedProcessCannotBeRecorded(t *testing.T) {
	command := exec.Command("/bin/sleep", "0")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if record, err := RecordProcess(command.Process.Pid); !errors.Is(err, ErrProcessEnded) {
		t.Fatalf("not collected yet: %+v %v", record, err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if record, err := RecordProcess(command.Process.Pid); !errors.Is(err, ErrProcessEnded) {
		t.Fatalf("collected: %+v %v", record, err)
	}
}

func TestARecordedClientThatCannotBeEndedIsReported(t *testing.T) {
	for name, change := range map[string]func(*processTree){
		"it does not end": func(tree *processTree) { tree.signal = func(int, syscall.Signal) error { return nil } },
		"it is protected": func(tree *processTree) { tree.signal = func(int, syscall.Signal) error { return syscall.EPERM } },
		"it is unreadable": func(tree *processTree) {
			tree.find = func(int) (runningProcess, error) { return runningProcess{}, syscall.EMFILE }
		},
	} {
		t.Run(name, func(t *testing.T) {
			tree := (&fakeSystem{running: []runningProcess{fakeProcess(0, -1)}}).tree()
			change(&tree)
			_, unreadable := tree.find(fakeRoot)
			if _, err := tree.end(fakeProcess(0, -1)); !errors.Is(err, ErrSandboxCleanup) || !errors.Is(err, unreadable) && unreadable != nil {
				t.Fatalf("taken for ended, or without its cause: %v", err)
			}
		})
	}
}

func TestARecordedClientIsEndedOnce(t *testing.T) {
	system := &fakeSystem{running: []runningProcess{fakeProcess(0, -1)}}
	if ended, err := system.tree().end(fakeProcess(0, -1)); err != nil || !ended || len(system.running) != 0 {
		t.Fatalf("ended: %v %v", ended, err)
	}
	if ended, err := system.tree().end(fakeProcess(0, -1)); err != nil || ended {
		t.Fatalf("a client that is gone was ended again: %v %v", ended, err)
	}
}
