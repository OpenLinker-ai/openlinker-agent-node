package sessionsandbox

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const megabyte = 1 << 20

func limitedSession(t *testing.T, limits Limits) *Session {
	t.Helper()
	c := configForTest(t)
	c.Limits = limits
	session, err := OpenClient(context.Background(), c, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func writeBytes(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func awaitLimit(t *testing.T, ctx context.Context, resource Resource) *LimitError {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(15 * time.Second):
		t.Fatalf("%s limit was never enforced", resource)
	}
	var limit *LimitError
	if !errors.As(context.Cause(ctx), &limit) || limit.Resource != resource {
		t.Fatalf("stopped for the wrong reason: %v", context.Cause(ctx))
	}
	return limit
}

func TestLimitsBelongToIsolationAndMustBeSane(t *testing.T) {
	c := configForTest(t)
	c.Limits = Limits{MaxProcesses: -1}
	if c.Validate() == nil {
		t.Fatal("negative process limit accepted")
	}
	for _, off := range []Config{{Mode: "off", Limits: Limits{MaxDiskBytes: 1}}, {Limits: Limits{MaxProcesses: 1}}, {Mode: "off", Retention: time.Hour}} {
		if off.Validate() == nil {
			t.Fatalf("limit accepted without isolation: %+v", off)
		}
	}
	c.Limits, c.Retention = Limits{}, -time.Hour
	if c.Validate() == nil {
		t.Fatal("negative retention accepted")
	}
}

func TestGuardStopsSessionDiskAndFileGrowth(t *testing.T) {
	t.Run("disk", func(t *testing.T) {
		session := limitedSession(t, Limits{MaxDiskBytes: 2 * megabyte})
		ctx, guard, err := session.Guard(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer guard.Stop()
		writeBytes(t, filepath.Join(session.Workspace(), "one"), megabyte+megabyte/2)
		writeBytes(t, filepath.Join(session.Temp(), "two"), megabyte+megabyte/2)
		if limit := awaitLimit(t, ctx, ResourceDisk); limit.Limit != 2*megabyte || !strings.Contains(limit.Error(), "2 MB") {
			t.Fatalf("unclear limit message: %v", limit)
		}
	})
	t.Run("file", func(t *testing.T) {
		session := limitedSession(t, Limits{MaxFileBytes: megabyte})
		ctx, guard, err := session.Guard(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer guard.Stop()
		writeBytes(t, filepath.Join(session.Workspace(), "large"), 2*megabyte)
		awaitLimit(t, ctx, ResourceFile)
	})
}

func storageCheck(t *testing.T, session *Session) func() error {
	t.Helper()
	guard := session.newGuard()
	existing, err := guard.probes.disk(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	check := guard.storageCheck(existing)
	return func() error { return check(context.Background()) }
}

func requireResource(t *testing.T, err error, resource Resource) {
	t.Helper()
	var limit *LimitError
	if !errors.As(err, &limit) || limit.Resource != resource {
		t.Fatalf("stopped for %v, want %s", err, resource)
	}
}

func TestAFullConversationCanStillBeUsedToDeleteFiles(t *testing.T) {
	for _, test := range []struct{ limit, start, allowed uint64 }{
		{limit: 10240 * megabyte, start: 0, allowed: 10240 * megabyte},
		{limit: 10240 * megabyte, start: 5000 * megabyte, allowed: 10240 * megabyte},
		{limit: 10240 * megabyte, start: 10240*megabyte - 1, allowed: 10304*megabyte - 1},
		{limit: 10240 * megabyte, start: 20000 * megabyte, allowed: 20064 * megabyte},
		{limit: 8 * megabyte, start: 0, allowed: 8 * megabyte},
		{limit: 8 * megabyte, start: 8 * megabyte, allowed: 9 * megabyte},
	} {
		used := test.start
		guard := &Guard{limits: Limits{MaxDiskBytes: test.limit}, probes: guardProbes{disk: func(context.Context) (diskUsage, error) { return diskUsage{total: used}, nil }}}
		check := guard.storageCheck(diskUsage{total: test.start})
		for _, use := range []uint64{test.start, test.allowed, test.start / 2} {
			used = use
			if err := check(context.Background()); err != nil {
				t.Fatalf("%+v: stopped at %d: %v", test, use, err)
			}
		}
		used = test.allowed + 1
		requireResource(t, check(context.Background()), ResourceDisk)
	}
}

func TestAnOldLargeFileDoesNotRaiseTheLimitOfOtherFiles(t *testing.T) {
	grow := func(t *testing.T, path string, size int) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(strings.Repeat("y", size)); errors.Join(err, file.Close()) != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name   string
		change func(t *testing.T, old, other string)
		again  func(t *testing.T, old, other string)
		stops  bool
	}{
		{name: "unchanged", change: func(*testing.T, string, string) {}},
		{name: "new small file", change: func(t *testing.T, _, other string) { writeBytes(t, other, megabyte/2) }},
		{name: "new large file", change: func(t *testing.T, _, other string) { writeBytes(t, other, 3*megabyte) }, stops: true},
		{name: "old file grows", change: func(t *testing.T, old, _ string) { grow(t, old, megabyte) }, stops: true},
		{name: "old file shrinks", change: func(t *testing.T, old, _ string) {
			if err := os.Truncate(old, 2*megabyte); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "old file is renamed", change: func(t *testing.T, old, other string) {
			if err := os.Rename(old, other); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "old file grows again after shrinking", change: func(t *testing.T, old, _ string) {
			if err := os.Truncate(old, 2*megabyte); err != nil {
				t.Fatal(err)
			}
		}, again: func(t *testing.T, old, _ string) { grow(t, old, megabyte) }, stops: true},
		{name: "old file is replaced", change: func(t *testing.T, old, _ string) {
			if err := os.Remove(old); err != nil {
				t.Fatal(err)
			}
			writeBytes(t, old, 3*megabyte)
		}, stops: true},
		{name: "old file is replaced later", change: func(t *testing.T, old, _ string) {
			if err := os.Remove(old); err != nil {
				t.Fatal(err)
			}
		}, again: func(t *testing.T, old, _ string) { writeBytes(t, old, 3*megabyte) }, stops: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := limitedSession(t, Limits{MaxFileBytes: megabyte})
			old, other := filepath.Join(session.Workspace(), "old"), filepath.Join(session.Workspace(), "other")
			writeBytes(t, old, 4*megabyte)
			check := storageCheck(t, session)
			for range 2 {
				if err := check(); err != nil {
					t.Fatalf("an unchanged conversation was stopped: %v", err)
				}
			}
			test.change(t, old, other)
			err := check()
			if test.again != nil {
				if err != nil {
					t.Fatalf("stopped too early: %v", err)
				}
				test.again(t, old, other)
				err = check()
			}
			if test.stops {
				requireResource(t, err, ResourceFile)
			} else if err != nil {
				t.Fatalf("stopped: %v", err)
			}
		})
	}
}

func TestGuardRefusesToStartWithoutFreeSpace(t *testing.T) {
	session := limitedSession(t, Limits{MinFreeDiskBytes: math.MaxInt64})
	_, guard, err := session.Guard(context.Background())
	if guard != nil {
		guard.Stop()
	}
	var limit *LimitError
	if !errors.As(err, &limit) || limit.Resource != ResourceFreeDisk || !strings.Contains(limit.Error(), "MB is free, or hardly any more files fit") {
		t.Fatalf("started on a full disk: %v", err)
	}
}

func TestAGuardThatCannotStartLeavesNoCheckRunning(t *testing.T) {
	entered, checking, looks := make(chan struct{}), atomic.Bool{}, 0
	guard := &Guard{
		limits: Limits{MinFreeDiskBytes: 1, MaxProcesses: 1}, timing: guardTiming{free: time.Millisecond, load: time.Millisecond},
		probes: guardProbes{
			free: func() (uint64, error) {
				if looks++; looks == 2 {
					checking.Store(true)
					close(entered)
					time.Sleep(200 * time.Millisecond)
					checking.Store(false)
				}
				return megabyte, nil
			},
			load: func() (providerprocess.Usage, error) {
				<-entered
				return providerprocess.Usage{}, errors.New("unreadable")
			},
		},
	}
	if _, err := guard.start(context.Background()); !errors.Is(err, ErrUsageUnmeasured) {
		t.Fatalf("the failure of the second check became %v", err)
	}
	if checking.Load() {
		t.Fatal("the first check still runs although the session is about to be released")
	}
}

func TestGuardStopsWhenFreeSpaceRunsOut(t *testing.T) {
	session := limitedSession(t, Limits{MinFreeDiskBytes: 100})
	guard := session.newGuard()
	guard.timing.free = 5 * time.Millisecond
	var free atomic.Uint64
	free.Store(101)
	guard.probes.free = func() (uint64, error) { return free.Load(), nil }
	ctx, err := guard.start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Stop()
	time.Sleep(30 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatalf("stopped above the reserve: %v", context.Cause(ctx))
	}
	free.Store(99)
	awaitLimit(t, ctx, ResourceFreeDisk)
}

func TestGuardStopsProcessAndMemoryGrowth(t *testing.T) {
	t.Run("processes", func(t *testing.T) {
		session := limitedSession(t, Limits{MaxProcesses: 3})
		ctx, guard, err := session.Guard(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer guard.Stop()
		command := exec.CommandContext(ctx, "/bin/sh", "-c", "for i in 1 2 3 4 5; do /bin/sleep 20 & done; wait")
		providerprocess.Configure(command)
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		guard.Track(command.Process)
		awaitLimit(t, ctx, ResourceProcesses)
		if err := command.Wait(); err == nil {
			t.Fatal("the limited process group was not stopped")
		}
	})
	t.Run("memory", func(t *testing.T) {
		session := limitedSession(t, Limits{MaxMemoryBytes: 64 * megabyte})
		guard := session.newGuard()
		guard.timing.load = 5 * time.Millisecond
		var memory atomic.Uint64
		memory.Store(64 * megabyte)
		guard.probes.load = func() (providerprocess.Usage, error) {
			return providerprocess.Usage{Processes: 1, MemoryBytes: memory.Load()}, nil
		}
		ctx, err := guard.start(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer guard.Stop()
		time.Sleep(30 * time.Millisecond)
		if ctx.Err() != nil {
			t.Fatalf("stopped at the limit instead of above it: %v", context.Cause(ctx))
		}
		memory.Store(65 * megabyte)
		awaitLimit(t, ctx, ResourceMemory)
	})
}

func TestGuardTreatsRepeatedMeasurementFailureAsUnsafe(t *testing.T) {
	for _, probe := range []string{"load", "disk", "free"} {
		t.Run(probe, func(t *testing.T) {
			session := limitedSession(t, Limits{MaxProcesses: 5, MaxDiskBytes: megabyte, MinFreeDiskBytes: 1})
			guard := session.newGuard()
			guard.timing = guardTiming{free: 5 * time.Millisecond, load: 5 * time.Millisecond, disk: 5 * time.Millisecond}
			var broken atomic.Bool
			var calls atomic.Int64
			answer := func(name string) error {
				if name != probe {
					return nil
				}
				if call := calls.Add(1); broken.Load() || call > 1 && call%2 == 0 {
					return errors.New("unreadable")
				}
				return nil
			}
			guard.probes.load = func() (providerprocess.Usage, error) { return providerprocess.Usage{}, answer("load") }
			guard.probes.disk = func(context.Context) (diskUsage, error) { return diskUsage{}, answer("disk") }
			guard.probes.free = func() (uint64, error) { return 10, answer("free") }
			ctx, err := guard.start(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer guard.Stop()
			for deadline := time.Now().Add(5 * time.Second); calls.Load() < 10; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("usage was not measured repeatedly")
				}
			}
			if ctx.Err() != nil {
				t.Fatalf("a single failed measurement stopped the run: %v", context.Cause(ctx))
			}
			broken.Store(true)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("repeated measurement failure was treated as no usage")
			}
			if !errors.Is(context.Cause(ctx), ErrUsageUnmeasured) {
				t.Fatalf("wrong cause: %v", context.Cause(ctx))
			}
		})
	}
}

func TestGuardWithoutLimitsAndAfterStopNeverIntervenes(t *testing.T) {
	session := limitedSession(t, Limits{})
	ctx, guard, err := session.Guard(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	guard.Track(nil)
	if ctx.Err() != nil {
		t.Fatal("disabled limits canceled the run")
	}
	guard.Stop()
	guard.Stop()
	var limit *LimitError
	if errors.As(context.Cause(ctx), &limit) || errors.Is(context.Cause(ctx), ErrUsageUnmeasured) {
		t.Fatalf("a normal stop looks like a limit: %v", context.Cause(ctx))
	}
	parent, cancel := context.WithCancel(context.Background())
	ctx, guard, err = session.Guard(parent)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	<-ctx.Done()
	guard.Stop()
	if !errors.Is(context.Cause(ctx), context.Canceled) {
		t.Fatalf("caller cancellation was relabeled: %v", context.Cause(ctx))
	}
}
