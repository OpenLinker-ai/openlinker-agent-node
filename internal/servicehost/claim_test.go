package servicehost

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestStartRequestIsClaimedByExactlyOneRun(t *testing.T) {
	for round := 0; round < 20; round++ {
		fixture := newTestHost(t)
		dir := seedService(t, fixture, "alpha", "OPENLINKER_URL=https://core.example")
		id := strings.Repeat("b", 32)
		if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		const contenders = 16
		runs := make([]*Run, contenders)
		failures := make([]error, contenders)
		var ready, done sync.WaitGroup
		start := make(chan struct{})
		for index := 0; index < contenders; index++ {
			ready.Add(1)
			done.Add(1)
			go func() {
				defer done.Done()
				ready.Done()
				<-start
				runs[index], failures[index] = fixture.OpenRun("alpha")
			}()
		}
		ready.Wait()
		close(start)
		done.Wait()
		claimed := 0
		identities := map[string]bool{}
		for index, run := range runs {
			if failures[index] != nil {
				t.Fatal(failures[index])
			}
			if run.startID == id {
				claimed++
			} else if run.startID != "" {
				t.Fatalf("a run holds a foreign start identifier %q", run.startID)
			}
			if !validStartID(run.runID) || identities[run.runID] {
				t.Fatalf("run identity %q is malformed or repeated", run.runID)
			}
			identities[run.runID] = true
		}
		if claimed != 1 {
			t.Fatalf("round %d: %d of %d concurrent runs claimed the start request", round, claimed, contenders)
		}
		for _, entry := range leftovers(t, dir) {
			if entry != EnvFileName {
				t.Fatalf("the claim left %s behind", entry)
			}
		}
	}
}

func TestRunReportsCarryTheIdentityOfTheirProcess(t *testing.T) {
	fixture := newTestHost(t)
	dir := seedService(t, fixture, "alpha", "OPENLINKER_URL=https://core.example")
	id := strings.Repeat("c", 32)
	if err := os.WriteFile(filepath.Join(dir, startRequestName), []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := fixture.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	first.Report(PhaseLocked, ReasonNone)
	written, found := readMarker(dir, id)
	if !found || written.RunID != first.runID || !validStartID(written.RunID) || written.PID != os.Getpid() {
		t.Fatalf("marker = %#v, run identity %q", written, first.runID)
	}
	latest, found := readMarkerFile(filepath.Join(dir, statusFileName))
	if !found || latest.RunID != first.runID {
		t.Fatalf("status file = %#v", latest)
	}
	second, err := fixture.OpenRun("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if second.runID == first.runID || second.startID != "" {
		t.Fatalf("a second run reused the identity or the start: %q %q", second.runID, second.startID)
	}
}
