package providerprocess

import (
	"errors"
	"os"
	"testing"
)

func TestMeterCountsNobodyElseWhenTheSessionIsGone(t *testing.T) {
	for name, change := range map[string]func(SandboxScope) error{
		"the lock was removed": func(scope SandboxScope) error { return os.Remove(scope.Hidden) },
		"the workspace is a link": func(scope SandboxScope) error {
			return errors.Join(os.Remove(scope.Writable), os.Symlink("/dev/null", scope.Writable))
		},
	} {
		t.Run(name, func(t *testing.T) {
			scope, _ := sandboxFixture(t)
			meter, err := NewMeter(scope)
			if err := errors.Join(err, change(scope)); err != nil {
				t.Fatal(err)
			}
			if usage, err := meter.Measure(); err == nil && usage.Processes > 0 {
				t.Fatalf("programs of somebody else were counted: %+v", usage)
			}
		})
	}
}

func TestMeterFindsProgramsThatLeftTheClient(t *testing.T) {
	scope, base := sandboxFixture(t)
	startDetached(t, "/", sessionSandbox(scope)...)
	startDetached(t, base)
	meter, err := NewMeter(scope)
	if err != nil {
		t.Fatal(err)
	}
	const shellAndSleep = 2
	usage, err := meter.Measure()
	if err != nil || usage.Processes < 1 || usage.Processes > shellAndSleep || usage.MemoryBytes == 0 {
		t.Fatalf("the program of the session was missed, or another one was counted: %+v %v", usage, err)
	}
}
