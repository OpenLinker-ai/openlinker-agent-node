//go:build darwin || linux

package sessionsandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
)

const attachments = "attachments"

func openSessionOf(t *testing.T, c Config) *Session {
	t.Helper()
	session, err := OpenClient(context.Background(), c, "conversation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

type nextOrder struct {
	session *Session
	client  testClient
	before  map[string]string
	used    time.Time
}

func lastUse(t *testing.T, control string) time.Time {
	t.Helper()
	info, err := os.Stat(control)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

func takeThePlace(t *testing.T, c Config, control string) nextOrder {
	t.Helper()
	reopen(control)
	if err := os.RemoveAll(control); err != nil {
		t.Fatal(err)
	}
	next := nextOrder{session: openSessionOf(t, c), client: startTestClient(t)}
	if next.session.control != control {
		t.Fatalf("the next order uses %s instead of %s", next.session.control, control)
	}
	directory := filepath.Join(next.session.Workspace(), attachments)
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
	if err := errors.Join(next.session.RecordClient(next.client.process), os.Mkdir(directory, 0o700), os.WriteFile(filepath.Join(directory, "image"), []byte("of the next order"), 0o600), os.Chmod(directory, 0o500)); err != nil {
		t.Fatal(err)
	}
	next.remember(t)
	return next
}

func (next *nextOrder) remember(t *testing.T) {
	t.Helper()
	leaveUnused(t, next.session.control, day)
	next.before, next.used = contents(t, next.session.control), lastUse(t, next.session.control)
}

func (next nextOrder) requireUntouched(t *testing.T) {
	t.Helper()
	requireContents(t, next.session.control, next.before)
	if used := lastUse(t, next.session.control); !used.Equal(next.used) {
		t.Errorf("the last use of the next session was changed from %s to %s", next.used, used)
	}
	if next.client.hasEnded() {
		t.Error("the client of the next order was ended")
	}
	if _, known := orders.Load(next.session.control); !known {
		t.Error("nobody can tell anymore that the next order is running")
	}
}

func TestAnOrderNeverTouchesTheSessionThatTookItsPlace(t *testing.T) {
	for name, act := range map[string]func(*testing.T, *Session) error{
		"its programs are stopped":    func(_ *testing.T, old *Session) error { return old.StopProcesses() },
		"its client is recorded":      func(t *testing.T, old *Session) error { return old.RecordClient(startTestClient(t).process) },
		"its attachments are removed": func(_ *testing.T, old *Session) error { return old.RemoveFromWorkspace(attachments) },
		"its use is recorded":         func(_ *testing.T, old *Session) error { return old.recordUse(old.config) },
		"it is closed":                func(_ *testing.T, old *Session) error { return old.Close() },
		"it is discarded":             func(_ *testing.T, old *Session) error { return old.Discard() },
		"new attachments are written": func(_ *testing.T, old *Session) error { return writeInto(old) },
		"its use is measured": func(t *testing.T, old *Session) error {
			ctx, guard, err := old.Guard(t.Context())
			guard.Stop()
			if err != nil && ctx != t.Context() {
				t.Error("the order was given a context that nobody watches")
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := retentionConfig(t)
			old := openSessionOf(t, c)
			temporary := old.temporary.path
			next := takeThePlace(t, c, old.control)
			if err := os.WriteFile(old.PolicyPath(), []byte("of the next order"), 0o600); err != nil {
				t.Fatal(err)
			}
			next.remember(t)
			began := time.Now()
			if err := act(t, old); !errors.Is(err, providerprocess.ErrSandboxCleanup) {
				t.Errorf("nobody was told that the session belongs to another order: %v", err)
			}
			if took := time.Since(began); took >= removalLimit {
				t.Errorf("tried for %s although the session does not come back", took)
			}
			next.requireUntouched(t)
			if err := old.Close(); exists(temporary) {
				t.Errorf("the order left its own temporary files behind: %v", err)
			}
			next.requireUntouched(t)
		})
	}
	t.Run("its attachments are opened", func(t *testing.T) {
		c := retentionConfig(t)
		old := openSessionOf(t, c)
		next := takeThePlace(t, c, old.control)
		old.ReopenInWorkspace(attachments)
		next.requireUntouched(t)
	})
}

func onceConfirmed(t *testing.T, order *Session, moment int, change func()) (confirmations func() int) {
	t.Helper()
	previous, own, count := holdsLock, order.lock, 0
	t.Cleanup(func() { holdsLock = previous })
	holdsLock = func(lock *appfiles.Lock, path string) bool {
		held := previous(lock, path)
		if held && lock == own {
			if count++; count == moment {
				change()
			}
		}
		return held
	}
	return func() int { return count }
}

func reopen(control string) {
	_ = os.Chmod(filepath.Join(control, "data", "workspace", attachments), 0o700)
}

func moveAway(t *testing.T, control string) {
	t.Helper()
	reopen(control)
	if err := os.Rename(control, control+"-moved"); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

const (
	remembered = "conversation"
	closing    = "it is closed"
	discarding = "it is discarded"
)

func remember(store *providersession.Store) bool {
	store.Sessions[remembered] = providersession.Record{SessionID: "of the lost order"}
	return true
}

var usesOfASession = map[string]func(*testing.T, *Session) error{
	"its programs are stopped":       func(_ *testing.T, old *Session) error { return old.StopProcesses() },
	"its client is recorded":         func(t *testing.T, old *Session) error { return old.RecordClient(startTestClient(t).process) },
	"its attachments are removed":    func(_ *testing.T, old *Session) error { return old.RemoveFromWorkspace(attachments) },
	"its use is recorded":            func(_ *testing.T, old *Session) error { return old.recordUse(old.config) },
	"its retention is recorded":      func(_ *testing.T, old *Session) error { return old.recordUse(Config{DataDir: old.config.DataDir}) },
	"its conversation is read":       func(_ *testing.T, old *Session) error { _, err := old.StoredConversation().Load(); return err },
	"its conversation is remembered": func(_ *testing.T, old *Session) error { return old.StoredConversation().Update(remember) },
	"it is measured":                 func(t *testing.T, old *Session) error { _, err := old.newGuard().probes.disk(t.Context()); return err },
	closing:                          func(_ *testing.T, old *Session) error { return old.Close() },
	discarding:                       func(_ *testing.T, old *Session) error { return old.Discard() },
	"new attachments are written":    func(_ *testing.T, old *Session) error { return writeInto(old) },
}

func TestWhateverAnOrderIsDoingWhenItsSessionIsReplacedTheNextOneIsLeftAlone(t *testing.T) {
	for name, act := range usesOfASession {
		t.Run(name, func(t *testing.T) {
			old, _ := sessionWithAttachments(t, retentionConfig(t))
			confirmed := onceConfirmed(t, old, 0, nil)
			if err := act(t, old); err != nil || confirmed() == 0 {
				t.Fatalf("an order that keeps its session: %v after %d confirmations", err, confirmed())
			}
			for moment := range confirmed() {
				for removal, remove := range map[string]func(*testing.T, string){"moved away": moveAway, "deleted": func(*testing.T, string) {}} {
					t.Run(fmt.Sprintf("%s after confirmation %d", removal, moment+1), func(t *testing.T) {
						c := retentionConfig(t)
						old, control := sessionWithAttachments(t, c)
						temporary, next := old.temporary.path, nextOrder{}
						onceConfirmed(t, old, moment+1, func() {
							remove(t, control)
							next = takeThePlace(t, c, control)
							if err := os.WriteFile(filepath.Join(control, "native-session.json"), []byte("{}"), 0o600); err != nil {
								t.Fatal(err)
							}
							next.remember(t)
						})
						err := act(t, old)
						if next.session == nil {
							t.Fatalf("the session was not replaced: %v", err)
						}
						if err != nil && !errors.Is(err, errSessionGone) {
							t.Errorf("the loss was reported as %v", err)
						}
						next.requireUntouched(t)
						finished := name == closing && moment+1 == confirmed()
						if err := errors.Join(err, old.Close()); !finished && !errors.Is(err, providerprocess.ErrSandboxCleanup) {
							t.Errorf("nobody was told that the session belongs to another order: %v", err)
						}
						next.requireUntouched(t)
						if exists(temporary) {
							t.Error("the order left its own temporary files behind")
						}
					})
				}
			}
		})
	}
}

func replaceByATwin(t *testing.T, control string) {
	t.Helper()
	moved := control + "-moved"
	if err := errors.Join(os.Rename(control, moved), os.Mkdir(control, 0o700), os.Link(filepath.Join(moved, lockName), filepath.Join(control, lockName))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopen(moved) })
	leaveUnused(t, control, day)
}

func TestAnOrderReachesItsFilesOnlyThroughTheDirectoryItTook(t *testing.T) {
	const stored = 1 << 20
	uses := maps.Clone(usesOfASession)
	maps.Copy(uses, map[string]func(*testing.T, *Session) error{
		"its directories are prepared": func(_ *testing.T, order *Session) error { return order.prepareDirectories() },
		"its policy is prepared":       func(_ *testing.T, order *Session) error { return order.create("policy") },
		"its attachments are opened": func(_ *testing.T, order *Session) error {
			order.ReopenInWorkspace(attachments)
			return nil
		},
		"its files are counted": func(t *testing.T, order *Session) error {
			used, err := order.newGuard().probes.disk(t.Context())
			if err == nil && used.total < stored {
				err = fmt.Errorf("only %d bytes were found", used.total)
			}
			return err
		},
		"its conversation is found": func(_ *testing.T, order *Session) error {
			store, err := order.StoredConversation().Load()
			if err == nil && store.Sessions[remembered].SessionID == "" {
				err = errors.New("the conversation was looked for elsewhere")
			}
			return err
		},
		"its client is found": func(_ *testing.T, order *Session) error {
			stopped, err := order.stopProcesses()
			if err == nil && !stopped {
				err = errors.New("the client was looked for elsewhere")
			}
			return err
		},
	})
	for name, use := range uses {
		t.Run(name, func(t *testing.T) {
			replaceSweep(t, func(providerprocess.SandboxScope) (int, error) { return 0, nil })
			order, control := sessionWithAttachments(t, retentionConfig(t))
			if err := errors.Join(
				os.WriteFile(filepath.Join(order.Workspace(), "result"), make([]byte, stored), 0o600),
				order.StoredConversation().Update(remember), order.RecordClient(startTestClient(t).process),
			); err != nil {
				t.Fatal(err)
			}
			replaceByATwin(t, control)
			before, used := contents(t, control), lastUse(t, control)
			if err := use(t, order); name != discarding && err != nil || name == discarding && !errors.Is(err, errSessionGone) {
				t.Errorf("ended with %v", err)
			}
			requireContents(t, control, before)
			if after := lastUse(t, control); !after.Equal(used) {
				t.Errorf("something was written at the place of the session at %s", after)
			}
		})
	}
}

func sessionWithAttachments(t *testing.T, c Config) (session *Session, control string) {
	t.Helper()
	session = openSessionOf(t, c)
	directory := filepath.Join(session.Workspace(), attachments)
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
	if err := errors.Join(os.Mkdir(directory, 0o700), os.WriteFile(filepath.Join(directory, "image"), []byte("of this order"), 0o600), os.Chmod(directory, 0)); err != nil {
		t.Fatal(err)
	}
	return session, session.control
}

func writeInto(session *Session) error {
	workspace, err := session.OpenWorkspace()
	if err != nil {
		return err
	}
	defer workspace.Close()
	err = cmp.Or(session.Confirm(), workspace.MkdirAll("inputs", 0o700), workspace.WriteFile(filepath.Join("inputs", "image"), nil, 0o600))
	return cmp.Or(session.Confirm(), err)
}

func TestTheRecordOfTheNextOrderIsNotRead(t *testing.T) {
	c := configForTest(t)
	old := openSessionOf(t, c)
	if err := os.RemoveAll(old.control); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(openSessionOf(t, c).control, clientRecordName)
	if err := syscall.Mkfifo(record, 0o600); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- old.StopProcesses() }()
	select {
	case err := <-stopped:
		if !errors.Is(err, providerprocess.ErrSandboxCleanup) {
			t.Errorf("the cleanup was reported as finished: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the order reads the record of another one")
		if reading, err := os.OpenFile(record, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = reading.Close()
		}
		<-stopped
	}
}

func TestARecordOfTheNextOrderIsNotTakenForAnEarlierClient(t *testing.T) {
	c := configForTest(t)
	old := openSessionOf(t, c)
	record := filepath.Join(old.control, clientRecordName)
	if err := syscall.Mkfifo(record, 0o600); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- old.StopProcesses() }()
	var reading *os.File
	for deadline := time.Now().Add(10 * time.Second); reading == nil; time.Sleep(time.Millisecond) {
		reading, _ = os.OpenFile(record, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if time.Now().After(deadline) {
			t.Fatal("the cleanup never read which client was started")
		}
	}
	next := takeThePlace(t, c, old.control)
	raw, err := os.ReadFile(record)
	if err == nil {
		_, err = reading.Write(raw)
	}
	if err := errors.Join(err, reading.Close()); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; !errors.Is(err, providerprocess.ErrSandboxCleanup) {
		t.Errorf("the cleanup was reported as finished: %v", err)
	}
	next.requireUntouched(t)
}

func TestASessionThatIsReplacedDuringItsCleanupIsLeftAlone(t *testing.T) {
	for name, clean := range map[string]func(Config) error{
		"when the next order opens it": func(c Config) error {
			_, err := OpenClient(context.Background(), c, "conversation")
			return err
		},
		"when the Node starts": func(c Config) error {
			_, err := StopLeftovers(context.Background(), c)
			return err
		},
		"when it has expired": func(c Config) error {
			_, err := Maintain(context.Background(), c)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := retentionConfig(t)
			_, control := sessionOfAKilledNode(t, c, "conversation")
			leaveUnused(t, control, 2*c.Retention)
			var next *nextOrder
			replaceSweep(t, func(providerprocess.SandboxScope) (int, error) {
				if next == nil {
					next = &nextOrder{}
					*next = takeThePlace(t, c, control)
				}
				return 0, nil
			})
			if err := clean(c); !errors.Is(err, providerprocess.ErrSandboxCleanup) {
				t.Errorf("the cleanup was reported as finished: %v", err)
			}
			if next == nil {
				t.Fatal("the session was not cleaned")
			}
			next.requireUntouched(t)
		})
	}
}

const (
	takenOver       = "taken over"
	beforeAnOpening = "before it is opened"
	beforeALock     = "before it is locked"
	afterALock      = "after it was locked"
)

var momentsOfTaking = []string{beforeAnOpening, beforeALock, afterALock}

func whileItIsTaken(t *testing.T, moment string, change func()) {
	t.Helper()
	open, lock, reached := openPlace, acquireLock, false
	t.Cleanup(func() { openPlace, acquireLock = open, lock })
	changeAt := func(now string) {
		if !reached && now == moment {
			reached = true
			change()
		}
	}
	openPlace = func(path string) (*os.Root, error) {
		changeAt(beforeAnOpening)
		return open(path)
	}
	acquireLock = func(path string) (*appfiles.Lock, error) {
		changeAt(beforeALock)
		held, err := lock(path)
		changeAt(afterALock)
		return held, err
	}
}

var changesOfAStoredSession = map[string]func(t *testing.T, c Config, control string) (requireUntouched func()){
	takenOver: func(t *testing.T, c Config, control string) func() {
		next := takeThePlace(t, c, control)
		return func() { next.requireUntouched(t) }
	},
	"replaced by one that nobody uses": func(t *testing.T, c Config, control string) func() {
		moveAway(t, control)
		if err := openSessionOf(t, c).Close(); err != nil {
			t.Fatal(err)
		}
		before, used := contents(t, control), lastUse(t, control)
		return func() {
			requireContents(t, control, before)
			if after := lastUse(t, control); !after.Equal(used) {
				t.Errorf("the last use of the new session was changed from %s to %s", used, after)
			}
		}
	},
	"deleted": func(t *testing.T, _ Config, control string) func() {
		if err := os.RemoveAll(control); err != nil {
			t.Fatal(err)
		}
		return func() {
			if exists(control) {
				t.Error("the deleted session is back")
			}
		}
	},
}

func TestAnOrderNeverWorksInASessionThatWasRemovedWhileItWasTaken(t *testing.T) {
	for name, change := range changesOfAStoredSession {
		if name == takenOver {
			continue
		}
		for _, moment := range momentsOfTaking {
			t.Run(name+" "+moment, func(t *testing.T) {
				c := configForTest(t)
				previous := openSessionOf(t, c)
				if err := previous.Close(); err != nil {
					t.Fatal(err)
				}
				whileItIsTaken(t, moment, func() { change(t, c, previous.control) })
				session := openSessionOf(t, c)
				workspace, err := session.OpenWorkspace()
				if err != nil {
					t.Fatal(err)
				}
				defer workspace.Close()
				if err := workspace.WriteFile("result", nil, 0o600); err != nil || !exists(filepath.Join(previous.control, "data", "workspace", "result")) || session.Confirm() != nil {
					t.Errorf("the order works in a session that is gone: %v", err)
				}
			})
		}
	}
}

func TestASessionThatIsReplacedWhileItIsTakenIsNotMaintained(t *testing.T) {
	for name, visit := range map[string]func(Config) error{
		"when the Node starts": func(c Config) error {
			stopped, err := StopLeftovers(context.Background(), c)
			if stopped != 0 {
				err = errors.Join(err, errors.New("programs were stopped"))
			}
			return err
		},
		"when it has expired": func(c Config) error {
			report, err := Maintain(context.Background(), c)
			if report != (MaintenanceReport{}) {
				err = errors.Join(err, errors.New("a session was removed"))
			}
			return err
		},
		"when its retention changed": func(c Config) error {
			c.Retention *= 2
			_, err := Maintain(context.Background(), c)
			return err
		},
	} {
		for change, replace := range changesOfAStoredSession {
			for _, moment := range momentsOfTaking {
				t.Run(name+" and it is "+change+" "+moment, func(t *testing.T) {
					c := retentionConfig(t)
					_, control := sessionOfAKilledNode(t, c, "conversation")
					leaveUnused(t, control, 2*c.Retention)
					var requireUntouched func()
					whileItIsTaken(t, moment, func() { requireUntouched = replace(t, c, control) })
					if err := visit(c); err != nil {
						t.Errorf("a session that somebody else changed was reported: %v", err)
					}
					if requireUntouched == nil {
						t.Fatal("the session was never taken")
					}
					requireUntouched()
				})
			}
		}
	}
}

func TestAnOrderEndsOnceAnotherSessionTookItsPlace(t *testing.T) {
	for name, limits := range map[string]Limits{
		"nothing":   {},
		"free disk": {MinFreeDiskBytes: 1},
		"processes": {MaxProcesses: 1 << 20},
		"disk":      {MaxDiskBytes: 1 << 50},
	} {
		t.Run(name, func(t *testing.T) {
			c := configForTest(t)
			c.Limits = limits
			old := openSessionOf(t, c)
			guard := old.newGuard()
			guard.timing = guardTiming{owner: time.Millisecond, free: time.Millisecond, load: time.Millisecond, disk: time.Millisecond}
			if limits != (Limits{}) {
				guard.probes.owner = nil
			}
			ctx, err := guard.start(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer guard.Stop()
			select {
			case <-ctx.Done():
				t.Fatalf("the order ended although its session is still there: %v", context.Cause(ctx))
			case <-time.After(200 * time.Millisecond):
			}
			next := takeThePlace(t, c, old.control)
			select {
			case <-ctx.Done():
				if cause := context.Cause(ctx); !errors.Is(cause, ErrUsageUnmeasured) || !errors.Is(cause, errSessionGone) {
					t.Fatalf("ended because of %v", cause)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the order goes on and measures the session of another one")
			}
			next.requireUntouched(t)
		})
	}
}
