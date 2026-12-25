package providerprocess

import (
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func endedClient(t *testing.T, arguments ...string) *os.ProcessState {
	t.Helper()
	command := exec.Command(os.Args[0], arguments...)
	_ = command.Run()
	if command.ProcessState == nil {
		t.Fatal("the client did not run")
	}
	return command.ProcessState
}

func TestCleanupIsRepeatedWhenAClientDidNotEndNormally(t *testing.T) {
	failure := errors.New("cleanup failed")
	ended, crashed := endedClient(t, "-test.run=^$"), endedClient(t, "-test.unknown")
	for name, test := range map[string]struct {
		client  *os.ProcessState
		results []error
		want    error
	}{
		"it ended normally":                     {client: ended, results: []error{nil}},
		"it was canceled or crashed":            {client: crashed, results: []error{nil, nil}},
		"nobody knows how it ended":             {results: []error{nil, nil}},
		"the first cleanup failed":              {client: crashed, results: []error{failure}, want: failure},
		"the second cleanup failed":             {client: crashed, results: []error{nil, failure}, want: failure},
		"it ended normally, the cleanup failed": {client: ended, results: []error{failure}, want: failure},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls []time.Time
			err := StopAfterExit(test.client, func() error {
				calls = append(calls, time.Now())
				if len(calls) > len(test.results) {
					return errors.New("one cleanup too many")
				}
				return test.results[len(calls)-1]
			})
			if !errors.Is(err, test.want) || test.want == nil && err != nil || len(calls) != len(test.results) {
				t.Fatalf("%d cleanups, error %v", len(calls), err)
			}
			if len(calls) == 2 && calls[1].Sub(calls[0]) < 400*time.Millisecond {
				t.Fatalf("a program that had just been started got only %s to enter its sandbox", calls[1].Sub(calls[0]))
			}
		})
	}
	if err := StopAfterExit(crashed, nil); err != nil {
		t.Fatalf("without anything to clean up: %v", err)
	}
}
