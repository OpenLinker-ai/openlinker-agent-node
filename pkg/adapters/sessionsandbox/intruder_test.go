//go:build darwin || linux

package sessionsandbox

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const (
	aLink      = "a link to a directory"
	anOpenLink = "a link to an empty directory"
	aDirectory = "a directory"
	aFile      = "a file"
	nothing    = "nothing"

	duringTheOrder  = "during the order"
	beforeItIsEmpty = "before its files are removed"
	onceItIsEmpty   = "once its files are removed"
)

var intruders = []string{aLink, anOpenLink, aDirectory, aFile, nothing}

func putInPlace(t *testing.T, place, kind string) (requireUntouched func()) {
	t.Helper()
	foreign, watched := place+"-foreign", []string{place}
	workspace := filepath.Join(foreign, dataName, workspaceName)
	if err := errors.Join(os.MkdirAll(workspace, 0o750), os.WriteFile(filepath.Join(workspace, "memory"), []byte("of somebody else"), 0o600),
		os.WriteFile(filepath.Join(foreign, recordName), []byte("of somebody else"), 0o600)); err != nil {
		t.Fatal(err)
	}
	var err error
	switch kind {
	case aLink:
		watched = append(watched, foreign)
		err = os.Symlink(foreign, place)
	case anOpenLink:
		empty := place + "-empty"
		watched = append(watched, empty)
		err = errors.Join(os.Mkdir(empty, 0o700), os.Symlink(empty, place))
	case aDirectory:
		err = os.Rename(foreign, place)
	case aFile:
		err = os.WriteFile(place, []byte("of somebody else"), 0o600)
	case nothing:
		watched = []string{foreign}
	}
	if err != nil {
		t.Fatal(err)
	}
	before := map[string]map[string]string{}
	for _, path := range watched {
		before[path] = contents(t, path)
	}
	return func() {
		t.Helper()
		for path, want := range before {
			if !exists(path) {
				t.Errorf("%s of somebody else was removed", kind)
				continue
			}
			requireContents(t, path, want)
		}
	}
}

func moveAwayAndPutInPlace(t *testing.T, place, kind string) (moved string, requireUntouched func()) {
	t.Helper()
	moved = place + "-moved"
	if err := os.Rename(place, moved); err != nil {
		t.Fatal(err)
	}
	return moved, putInPlace(t, place, kind)
}

func duringTheRemovalOf(t *testing.T, last, moment string, change func()) {
	t.Helper()
	previous, changed := emptyDirectory, false
	t.Cleanup(func() { emptyDirectory = previous })
	emptyDirectory = func(top *os.Root, kept string) error {
		now := !changed && kept == last
		if now && moment == beforeItIsEmpty {
			changed = true
			change()
		}
		err := previous(top, kept)
		if now && moment == onceItIsEmpty {
			changed = true
			change()
		}
		return err
	}
}

func requireReported(t *testing.T, err error, kind string) {
	t.Helper()
	if kind == nothing && err != nil || kind != nothing && !errors.Is(err, providerprocess.ErrSandboxCleanup) {
		t.Errorf("with %s in the place the removal ended with %v", kind, err)
	}
}

func retiredSession(t *testing.T, root string) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(root, expiredPrefix+"*"))
	if err != nil || len(found) != 1 {
		t.Fatalf("the sessions being removed are %q: %v", found, err)
	}
	return found[0]
}

const expiration = "it has expired"

var removalsOfASession = map[string]func(t *testing.T, c Config) (remove func() error){
	expiration: func(t *testing.T, c Config) func() error {
		control, _ := retainedSession(t, c, "removed")
		leaveUnused(t, control, 2*c.Retention)
		return func() error { _, err := Maintain(context.Background(), c); return err }
	},
	"its removal was interrupted": func(t *testing.T, c Config) func() error {
		control, _ := retainedSession(t, c, "removed")
		retireSession(t, control)
		return func() error { _, err := Maintain(context.Background(), c); return err }
	},
	discarding: func(t *testing.T, c Config) func() error {
		session := openSessionOf(t, c)
		if err := os.WriteFile(filepath.Join(session.Workspace(), "memory"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return session.Discard
	},
}

func TestWhatTakesThePlaceOfASessionIsNotRemovedWithIt(t *testing.T) {
	for reason, prepare := range removalsOfASession {
		for _, kind := range intruders {
			for _, moment := range []string{beforeItIsEmpty, onceItIsEmpty} {
				t.Run(kind+" when "+reason+" "+moment, func(t *testing.T) {
					c := retentionConfig(t)
					remove := prepare(t, c)
					var moved string
					var requireUntouched func()
					duringTheRemovalOf(t, recordName, moment, func() {
						moved, requireUntouched = moveAwayAndPutInPlace(t, retiredSession(t, c.Root), kind)
					})
					err := remove()
					if requireUntouched == nil {
						t.Fatalf("the session was never removed: %v", err)
					}
					requireReported(t, err, kind)
					requireUntouched()
					requireEntries(t, moved)
				})
			}
		}
	}
}

func shortTemporaryRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "olt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

func requireContinues(t *testing.T, session *Session) diskUsage {
	t.Helper()
	probes := session.newGuard().probes
	free, freeErr := probes.free()
	usage, diskErr := probes.disk(t.Context())
	if err := errors.Join(probes.owner(), freeErr, diskErr); err != nil || free == 0 {
		t.Errorf("the order would be stopped: %v", err)
	}
	return usage
}

var endsOfAnOrder = map[string]func(*Session) error{"closed": (*Session).Close, "discarded": (*Session).Discard}

func TestAnOrderMayDoWhatItLikesWithItsTemporaryDirectory(t *testing.T) {
	createAgain := func(mode fs.FileMode) func(place, outside string) error {
		return func(place, _ string) error {
			return errors.Join(os.Mkdir(place, 0o700), os.WriteFile(filepath.Join(place, "file"), nil, 0o600), os.Chmod(place, mode))
		}
	}
	for name, change := range map[string]func(place, outside string) error{
		"removed":                 func(_, _ string) error { return nil },
		"created again":           createAgain(0o755),
		"created again and shut":  createAgain(0),
		"a link to the outside":   func(place, outside string) error { return os.Symlink(outside, place) },
		"a link to the directory": func(place, _ string) error { return os.Symlink(".", place) },
		"a file":                  func(place, _ string) error { return os.WriteFile(place, nil, 0) },
		"a pipe":                  func(place, _ string) error { return unix.Mkfifo(place, 0) },
	} {
		for way, end := range endsOfAnOrder {
			t.Run(name+" before it is "+way, func(t *testing.T) {
				c, outside := retentionConfig(t), t.TempDir()
				c.TempRoot = shortTemporaryRoot(t)
				session := openSessionOf(t, c)
				if err := errors.Join(os.WriteFile(filepath.Join(outside, "file"), []byte("of the seller"), 0o600), os.WriteFile(filepath.Join(session.Temp(), "file"), nil, 0o600)); err != nil {
					t.Fatal(err)
				}
				before := contents(t, outside)
				if err := errors.Join(os.RemoveAll(session.Temp()), change(session.Temp(), outside)); err != nil {
					t.Fatal(err)
				}
				requireContinues(t, session)
				if err := end(session); err != nil {
					t.Errorf("the order failed: %v", err)
				}
				requireEntries(t, c.TempRoot)
				requireContents(t, outside, before)
			})
		}
	}
}

func TestDirectoriesThatSomebodyElseRemovedAreNoFailure(t *testing.T) {
	remove := func(t *testing.T, place string) {
		t.Helper()
		if err := os.RemoveAll(place); err != nil {
			t.Fatal(err)
		}
	}
	requireQuick := func(t *testing.T, end func() error) {
		t.Helper()
		began := time.Now()
		if err := end(); err != nil {
			t.Errorf("ended with %v", err)
		}
		if took := time.Since(began); took >= removalLimit {
			t.Errorf("waited %s for a directory that is gone", took)
		}
	}
	for _, moment := range []string{duringTheOrder, beforeItIsEmpty, onceItIsEmpty} {
		for way, end := range endsOfAnOrder {
			t.Run("temporary files "+moment+" that is "+way, func(t *testing.T) {
				c := retentionConfig(t)
				c.TempRoot = shortTemporaryRoot(t)
				session := openSessionOf(t, c)
				writeBytes(t, filepath.Join(session.Temp(), "file"), 1)
				if moment == duringTheOrder {
					remove(t, session.temporary.path)
					requireContinues(t, session)
				} else {
					duringTheRemovalOf(t, "", moment, func() { remove(t, session.temporary.path) })
				}
				requireQuick(t, func() error { return end(session) })
				requireEntries(t, c.TempRoot)
			})
		}
	}
	for reason, prepare := range removalsOfASession {
		for _, moment := range []string{beforeItIsEmpty, onceItIsEmpty} {
			t.Run("a session when "+reason+" "+moment, func(t *testing.T) {
				c := retentionConfig(t)
				end := prepare(t, c)
				duringTheRemovalOf(t, recordName, moment, func() { remove(t, retiredSession(t, c.Root)) })
				requireQuick(t, end)
				requireEntries(t, c.Root)
			})
		}
	}
}

func TestWhatTakesThePlaceOfTemporaryFilesIsLeftAlone(t *testing.T) {
	for way, end := range endsOfAnOrder {
		for _, kind := range intruders {
			for _, moment := range []string{duringTheOrder, beforeItIsEmpty, onceItIsEmpty} {
				t.Run(kind+" "+moment+" that is "+way, func(t *testing.T) {
					c := retentionConfig(t)
					c.TempRoot = shortTemporaryRoot(t)
					session := openSessionOf(t, c)
					locked := filepath.Join(session.Temp(), "locked")
					if err := os.Mkdir(locked, 0o700); err != nil {
						t.Fatal(err)
					}
					writeBytes(t, filepath.Join(locked, "file"), megabyte)
					lockDirectory(t, locked, 0)
					var moved string
					var requireUntouched func()
					replace := func() { moved, requireUntouched = moveAwayAndPutInPlace(t, session.temporary.path, kind) }
					if moment == duringTheOrder {
						replace()
						if usage := requireContinues(t, session); usage.total < megabyte || usage.total > 2*megabyte {
							t.Errorf("the temporary files of the order were measured wrongly: %+v", usage)
						}
						requireUntouched()
					} else {
						duringTheRemovalOf(t, "", moment, replace)
					}
					err := end(session)
					if requireUntouched == nil {
						t.Fatalf("the temporary files were never removed: %v", err)
					}
					requireReported(t, err, kind)
					requireUntouched()
					requireEntries(t, moved)
				})
			}
		}
	}
}

func TestAnOrderNeverUsesATemporaryDirectoryOfSomebodyElse(t *testing.T) {
	for _, kind := range intruders {
		t.Run(kind, func(t *testing.T) {
			c := configForTest(t)
			c.TempRoot = shortTemporaryRoot(t)
			previous := makeDirectory
			t.Cleanup(func() { makeDirectory = previous })
			var requireUntouched func()
			makeDirectory = func(path string, mode fs.FileMode) error {
				err := errors.Join(previous(path, mode), os.Remove(path))
				requireUntouched = putInPlace(t, path, kind)
				return err
			}
			session, err := OpenClient(t.Context(), c, "somebody else")
			if err == nil {
				t.Errorf("an order uses %s of somebody else", kind)
				_ = session.Close()
			}
			requireUntouched()
			makeDirectory = previous
			session, err = OpenClient(t.Context(), c, "somebody else")
			if err != nil {
				t.Fatalf("the next order is refused: %v", err)
			}
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func whenTemporaryFilesAreOpened(t *testing.T, change func(place string) error) {
	t.Helper()
	previous := openPlace
	t.Cleanup(func() { openPlace = previous })
	openPlace = func(path string) (*os.Root, error) {
		if place := filepath.Clean(path); strings.HasPrefix(filepath.Base(place), "olns-") {
			if err := change(place); err != nil {
				return nil, err
			}
		}
		return previous(path)
	}
}

func TestATemporaryDirectoryThatCannotBeUsedIsRemovedAgain(t *testing.T) {
	for reason, prevent := range map[string]func(t *testing.T){
		"it cannot be written": func(t *testing.T) {
			previous := makeDirectory
			t.Cleanup(func() { makeDirectory = previous })
			makeDirectory = func(path string, _ fs.FileMode) error { return previous(path, 0o500) }
		},
		"it cannot be opened": func(t *testing.T) {
			whenTemporaryFilesAreOpened(t, func(string) error { return unix.EMFILE })
		},
	} {
		t.Run(reason, func(t *testing.T) {
			c := configForTest(t)
			c.TempRoot = shortTemporaryRoot(t)
			prevent(t)
			if _, err := OpenClient(t.Context(), c, "files"); err == nil {
				t.Fatal("an order works without a place for its temporary files")
			}
			requireEntries(t, c.TempRoot)
		})
	}
}

func TestAnEmptyDirectoryThatTakesThePlaceOfANewOneIsNotRemoved(t *testing.T) {
	c := configForTest(t)
	c.TempRoot = shortTemporaryRoot(t)
	taken := ""
	whenTemporaryFilesAreOpened(t, func(place string) error {
		taken = filepath.Base(place)
		return errors.Join(os.Rename(place, place+"-moved"), os.Mkdir(place, 0o700))
	})
	if _, err := OpenClient(t.Context(), c, "files"); err == nil {
		t.Fatal("an order uses a directory of somebody else")
	}
	requireEntries(t, c.TempRoot, taken, taken+"-moved")
}

func attachmentsReplacedOnceOpened(t *testing.T, session *Session) (attachments, kept string) {
	t.Helper()
	kept, attachments = filepath.Join(session.Workspace(), "kept"), filepath.Join(session.Workspace(), "attachments")
	if err := errors.Join(os.RemoveAll(attachments+"-moved"), os.MkdirAll(filepath.Join(attachments, "deep"), 0o700), os.MkdirAll(kept, 0o700), os.WriteFile(filepath.Join(kept, "file"), []byte("of the buyer"), 0o600)); err != nil {
		t.Fatal(err)
	}
	previous, replaced := openDirectory, false
	t.Cleanup(func() {
		openDirectory = previous
		if !replaced {
			t.Error("the attachments were never opened")
		}
	})
	openDirectory = func(parent *os.Root, name string) (*os.Root, error) {
		if name == filepath.Base(attachments) && !replaced {
			replaced = true
			if err := errors.Join(os.Rename(attachments, attachments+"-moved"), os.Symlink(filepath.Base(kept), attachments)); err != nil {
				t.Error(err)
			}
		}
		return previous(parent, name)
	}
	return attachments, kept
}

func TestWhatTakesTheNameOfADirectoryBeingRemovedIsNotEntered(t *testing.T) {
	session := openSessionOf(t, retentionConfig(t))
	attachments, kept := attachmentsReplacedOnceOpened(t, session)
	before := contents(t, kept)
	if err := session.RemoveFromWorkspace(filepath.Base(attachments)); err != nil || exists(attachments) {
		t.Errorf("the attachments are still there: %v", err)
	}
	requireContents(t, kept, before)
}

func TestALinkIsNeverTakenForASession(t *testing.T) {
	for purpose, use := range map[string]func(link string) error{
		"to use it": func(link string) error {
			owned, err := takeSession(link)
			if err == nil {
				_ = owned.release()
			}
			return err
		},
		"to finish its removal": removeLeftover,
	} {
		t.Run(purpose, func(t *testing.T) {
			c := retentionConfig(t)
			control, _ := retainedSession(t, c, "kept")
			link, before := filepath.Join(c.Root, "link"), contents(t, control)
			if err := os.Symlink(control, link); err != nil {
				t.Fatal(err)
			}
			if err := use(link); !errors.Is(err, errReplaced) || !exists(link) {
				t.Errorf("a link was taken for a session: %v", err)
			}
			requireContents(t, control, before)
		})
	}
}

func TestASessionThatWasMovedByMistakeIsNeverRemoved(t *testing.T) {
	for _, reason := range []string{expiration, discarding} {
		t.Run(reason, func(t *testing.T) {
			c := retentionConfig(t)
			remove := removalsOfASession[reason](t, c)
			other, memory := retainedSession(t, c, "somebody else")
			kept, err := os.Stat(memory)
			if err != nil {
				t.Fatal(err)
			}
			previous, moves := renameDirectory, 0
			t.Cleanup(func() { renameDirectory = previous })
			renameDirectory = func(from, to string) error {
				if moves++; moves > 1 {
					return previous(from, to)
				}
				return errors.Join(os.Rename(from, from+"-moved"), os.Rename(other, from), previous(from, to), os.Mkdir(from, 0o700))
			}
			if err := remove(); !errors.Is(err, errSessionGone) || moves < 2 {
				t.Errorf("a session of somebody else was moved: %v", err)
			}
			requireMaintenance(t, c, MaintenanceReport{Unrecorded: 1})
			found, err := filepath.Glob(filepath.Join(c.Root, "*", dataName, workspaceName, "memory"))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(found, func(path string) bool { info, err := os.Stat(path); return err == nil && os.SameFile(info, kept) }) {
				t.Errorf("the session of somebody else was removed, left are %q", found)
			}
		})
	}
}

func filesOpen(t *testing.T) int {
	t.Helper()
	listing, err := os.Open("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer listing.Close()
	found, err := listing.Readdirnames(-1)
	if err != nil {
		t.Fatal(err)
	}
	return len(found)
}

func TestEveryDirectoryOfASessionIsClosedAgain(t *testing.T) {
	uses := map[string]func(*testing.T, Config){
		"an order": func(t *testing.T, c Config) {
			session, err := OpenClient(t.Context(), c, "files")
			if err != nil {
				t.Fatal(err)
			}
			_, guard, err := session.Guard(t.Context())
			guard.Stop()
			if err := errors.Join(err, session.Close(), session.Close(), session.Discard()); err != nil {
				t.Fatal(err)
			}
		},
		"an order whose attachments are replaced": func(t *testing.T, c Config) {
			session := openSessionOf(t, c)
			attachments, _ := attachmentsReplacedOnceOpened(t, session)
			if err := errors.Join(session.RemoveFromWorkspace(filepath.Base(attachments)), session.Close()); err != nil {
				t.Fatal(err)
			}
		},
		"an order that is refused": func(t *testing.T, c Config) {
			c.TempRoot = shortTemporaryRoot(t)
			previous := makeDirectory
			defer func() { makeDirectory = previous }()
			makeDirectory = func(path string, mode fs.FileMode) error {
				return errors.Join(previous(path, mode), os.WriteFile(filepath.Join(path, "file"), nil, 0o600))
			}
			if _, err := OpenClient(t.Context(), c, "files"); err == nil {
				t.Fatal("the order was not refused")
			}
		},
	}
	for reason, prepare := range removalsOfASession {
		for _, kind := range intruders {
			uses[reason+" and "+kind+" takes its place"] = func(t *testing.T, c Config) {
				remove := prepare(t, c)
				duringTheRemovalOf(t, recordName, beforeItIsEmpty, func() {
					_, _ = moveAwayAndPutInPlace(t, retiredSession(t, c.Root), kind)
				})
				_ = remove()
				if err := errors.Join(os.RemoveAll(c.Root), os.Mkdir(c.Root, 0o700)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for name, use := range uses {
		t.Run(name, func(t *testing.T) {
			c := retentionConfig(t)
			use(t, c)
			defer debug.SetGCPercent(debug.SetGCPercent(-1))
			before := filesOpen(t)
			for range 3 {
				use(t, c)
			}
			if after := filesOpen(t); after != before {
				t.Errorf("%d files are open instead of %d", after, before)
			}
		})
	}
}
