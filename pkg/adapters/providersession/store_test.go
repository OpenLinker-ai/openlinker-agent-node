package providersession

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStoreKeepsLegacyFormatAndExactKeyDomain(t *testing.T) {
	const key = "8433f70bde587dd3c1c61314631fa3e23f31b596cd472dafa3eb6ac55693b88c"
	if Key(" claude ", "workspace", " root-context ") != key || KeyHash("claude", "workspace", "root-context") != key[:24] {
		t.Fatal("pre-extraction key domain changed")
	}
	if Path("  /explicit/store  ", "ignored", "ignored") != "/explicit/store" {
		t.Fatal("configured path semantics changed")
	}
	path := filepath.Join(t.TempDir(), "session.json")
	legacy := []byte(`{"sessions":{"` + key + `":{"session_id":"legacy","session_key_hash":"` + key[:24] + `","workspace":"workspace"}}}`)
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	read := Read(path)
	if read.Sessions[key].SessionID != "legacy" || read.Sessions[key].ClientModeGeneration != 0 {
		t.Fatal(read)
	}
	if err := Update(path, func(store *Store) bool { delete(store.Sessions, key); return false }); err != nil {
		t.Fatal(err)
	}
	unchanged, err := os.ReadFile(path)
	if err != nil || string(unchanged) != string(legacy) {
		t.Fatal("read/no-op rewrote legacy file", err)
	}
	record := Record{SessionID: "next", SessionKeyHash: key[:24], Workspace: "workspace", ClientMode: "standard", ClientModeGeneration: 7, HistorySeen: []string{"seen"}, UpdatedAt: "2026-09-10T00:00:00Z"}
	if err := Update(path, func(store *Store) bool { store.Sessions[key] = record; return true }); err != nil {
		t.Fatal(err)
	}
	if got := Read(path).Sessions[key]; !reflect.DeepEqual(got, record) {
		t.Fatalf("record changed: %#v", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Freeze wire field names independently of the public Record type.
	want := map[string]any{"sessions": map[string]any{key: map[string]any{"session_id": "next", "session_key_hash": key[:24], "workspace": "workspace", "client_mode": "standard", "client_mode_generation": float64(7), "history_seen": []any{"seen"}, "updated_at": "2026-09-10T00:00:00Z"}}}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("wire format changed: %s %v", raw, err)
	}
	info, err := os.Stat(path)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatal("lost owner-only mode", err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".sessions-*.tmp"))
	if len(leftovers) != 0 {
		t.Fatal("temporary session files remain")
	}
}

var errAnotherOwner = errors.New("another owner")

func rememberNew(store *Store) bool {
	store.Sessions["key"] = Record{SessionID: "new"}
	return true
}

func seedStore(t *testing.T, path, id string) {
	t.Helper()
	raw, err := json.Marshal(Store{Sessions: map[string]Record{"key": {SessionID: id}}})
	if err := errors.Join(err, os.WriteFile(path, raw, 0o600)); err != nil {
		t.Fatal(err)
	}
}

func useStore(file File, use string) (id string, err error) {
	if use == "read" {
		store, err := file.Load()
		if store.Sessions == nil {
			return "", errors.Join(err, errors.New("a map is missing"))
		}
		return store.Sessions["key"].SessionID, err
	}
	return "", file.Update(func(store *Store) bool { return use == "change" && rememberNew(store) })
}

func TestALostFileIsReportedAndLeftAlone(t *testing.T) {
	for use, confirmations := range map[string]int{"read": 2, "leave": 2, "change": 3} {
		for lost := 1; lost <= confirmations+1; lost++ {
			t.Run(fmt.Sprintf("%s, lost at confirmation %d", use, lost), func(t *testing.T) {
				path, asked := filepath.Join(t.TempDir(), "sessions.json"), 0
				seedStore(t, path, "old")
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				id, err := useStore(File{Path: path, Owned: func() error {
					if asked++; asked >= lost {
						return errAnotherOwner
					}
					return nil
				}}, use)
				if lost > confirmations {
					if err != nil || asked != confirmations || use == "read" && id != "old" {
						t.Fatalf("a file that was not lost: %q %v after %d confirmations", id, err, asked)
					}
					return
				}
				if !errors.Is(err, errAnotherOwner) || id != "" {
					t.Errorf("the loss was reported as %v together with %q", err, id)
				}
				entries, err := os.ReadDir(filepath.Dir(path))
				after, readErr := os.ReadFile(path)
				if err := errors.Join(err, readErr); err != nil || len(entries) != 1 || string(after) != string(before) {
					t.Errorf("the file of another owner was changed: %v %v %s", err, entries, after)
				}
			})
		}
	}
}

func TestAFileIsReadBetweenTwoConfirmations(t *testing.T) {
	for _, use := range []string{"read", "change"} {
		t.Run(use, func(t *testing.T) {
			path, versions, asked := filepath.Join(t.TempDir(), "sessions.json"), t.TempDir(), 0
			seedStore(t, path, "version 0")
			for version := 1; version <= 2; version++ {
				seedStore(t, filepath.Join(versions, fmt.Sprint(version)), fmt.Sprintf("version %d", version))
			}
			file := File{Path: path, Owned: func() error {
				if asked++; asked > 2 {
					return nil
				}
				return os.Rename(filepath.Join(versions, fmt.Sprint(asked)), path)
			}}
			var found string
			var err error
			if use == "read" {
				found, err = useStore(file, use)
			} else {
				err = file.Update(func(store *Store) bool { found = store.Sessions["key"].SessionID; return false })
			}
			if err != nil || found != "version 1" {
				t.Fatalf("the file was not read right after its owner had been confirmed: %q %v", found, err)
			}
		})
	}
}

func TestAFileThatIsLostWhileItsTurnComesIsLeftAlone(t *testing.T) {
	for _, use := range []string{"read", "leave", "change"} {
		t.Run(use, func(t *testing.T) {
			path, owned := filepath.Join(t.TempDir(), "sessions.json"), true
			seedStore(t, path, "old")
			file := File{Path: path, Owned: func() error {
				if owned {
					return nil
				}
				return errAnotherOwner
			}}
			held, release, used := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				_ = Update(filepath.Join(t.TempDir(), "other"), func(*Store) bool {
					close(held)
					<-release
					owned = false
					return false
				})
			}()
			<-held
			go func() {
				_, err := useStore(file, use)
				used <- err
			}()
			time.Sleep(50 * time.Millisecond)
			close(release)
			if err := <-used; !errors.Is(err, errAnotherOwner) {
				t.Errorf("the loss was reported as %v", err)
			}
			if id := Read(path).Sessions["key"].SessionID; id != "old" {
				t.Errorf("the file of another owner now holds %q", id)
			}
		})
	}
}

func TestStoreReadsUnsafeOrInvalidRecordsAsEmpty(t *testing.T) {
	for _, raw := range []string{"not-json", "null", `{"sessions":null}`, strings.Repeat("x", MaxStoreBytes+1)} {
		path := filepath.Join(t.TempDir(), "invalid.json")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if store := Read(path); store.Sessions == nil || len(store.Sessions) != 0 {
			t.Fatal("invalid file accepted")
		}
	}
	if runtime.GOOS == "windows" {
		return
	} // Existing Windows ownership semantics are not POSIX permissions.
	for _, mode := range []string{"symlink", "world-readable", "directory"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			target, path := filepath.Join(dir, "target"), filepath.Join(dir, "store")
			original := []byte(`{"sessions":{"key":{"session_id":"protected"}}}`)
			if err := os.WriteFile(target, original, 0o600); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "symlink":
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "world-readable":
				if err := os.WriteFile(path, original, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if len(Read(path).Sessions) != 0 {
				t.Fatal("unsafe file accepted")
			}
			err := Update(path, func(store *Store) bool { store.Sessions["new"] = Record{SessionID: "new"}; return true })
			if err == nil || !strings.Contains(err.Error(), "owner-only regular non-symlink") {
				t.Fatal("unsafe replacement accepted", err)
			}
			preserved, err := os.ReadFile(target)
			if err != nil || string(preserved) != string(original) {
				t.Fatal("target overwritten", err)
			}
		})
	}
}

func TestStoreUpdateSerializesAndRejectsOversizeWithoutReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	var group sync.WaitGroup
	failures := make(chan error, 32)
	for index := range 32 {
		group.Add(1)
		go func() {
			defer group.Done()
			failures <- Update(path, func(store *Store) bool {
				store.Sessions[fmt.Sprint(index)] = Record{SessionID: fmt.Sprint(index)}
				return true
			})
		}()
	}
	group.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(Read(path).Sessions) != 32 {
		t.Fatal("lost a concurrent update")
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	err = Update(path, func(store *Store) bool {
		store.Sessions["huge"] = Record{SessionID: strings.Repeat("x", MaxStoreBytes)}
		return true
	})
	if err == nil || err.Error() != "provider session store exceeds size limit" {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatal("failed update replaced prior state", err)
	}
}

func TestSessionLockSerializesOnlyMatchingScopeAndReleasesEntry(t *testing.T) {
	release := Lock("claude", "workspace", "same")
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	acquired, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); next := Lock("claude", "workspace", "same"); close(acquired); next() }()
	// Wait for the second caller to register, proving it actually contended.
	deadline := time.Now().Add(time.Second)
	key := Key("claude", "workspace", "same")
	for {
		sessionLocks.Lock()
		refs := sessionLocks.entries[key].refs
		sessionLocks.Unlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("positive contention observation timed out")
		}
		runtime.Gosched()
	}
	select {
	case <-acquired:
		t.Fatal("same scope was not serialized")
	default:
	}
	other := Lock("codex", "workspace", "same")
	other()
	release()
	released = true
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waiter did not resume")
	}
	sessionLocks.Lock()
	_, retained := sessionLocks.entries[key]
	sessionLocks.Unlock()
	if retained {
		t.Fatal("released scope leaked lock entry")
	}
}

func callersOf(sessionKey string) int {
	sessionLocks.Lock()
	defer sessionLocks.Unlock()
	if entry := sessionLocks.entries[Key("claude", "workspace", sessionKey)]; entry != nil {
		return entry.refs
	}
	return 0
}

func untilCallers(t *testing.T, sessionKey string, want int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); callersOf(sessionKey) != want; runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatalf("%d callers use the session instead of %d", callersOf(sessionKey), want)
		}
	}
}

func lockedWithin(t *testing.T, ctx context.Context, sessionKey string) (release func(), err error) {
	t.Helper()
	type outcome struct {
		release func()
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		release, err := LockContext(ctx, "claude", "workspace", sessionKey)
		done <- outcome{release, err}
	}()
	select {
	case got := <-done:
		return got.release, got.err
	case <-time.After(5 * time.Second):
		t.Fatal("a caller whose order has ended still waits for the session")
		return nil, nil
	}
}

func TestACallerStopsWaitingForASessionWhenItsOrderEnds(t *testing.T) {
	for name, test := range map[string]struct {
		order func() (context.Context, context.CancelFunc)
		want  error
	}{
		"canceled": {func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }, context.Canceled},
		"out of time": {func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 50*time.Millisecond)
		}, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			release := Lock("claude", "workspace", name)
			order, end := test.order()
			defer end()
			if test.want == context.Canceled {
				go func() {
					for callersOf(name) != 2 {
						runtime.Gosched()
					}
					end()
				}()
			}
			if got, err := lockedWithin(t, order, name); !errors.Is(err, test.want) || got != nil {
				t.Fatalf("the caller received %v", err)
			}
			if callers := callersOf(name); callers != 1 {
				t.Fatalf("%d callers are counted after one of two left", callers)
			}
			next := make(chan func(), 1)
			go func() { next <- Lock("claude", "workspace", name) }()
			untilCallers(t, name, 2)
			select {
			case <-next:
				t.Fatal("two orders use one session")
			case <-time.After(50 * time.Millisecond):
			}
			release()
			select {
			case finish := <-next:
				finish()
			case <-time.After(5 * time.Second):
				t.Fatal("the next order never received the session")
			}
			if callers := callersOf(name); callers != 0 {
				t.Fatalf("%d callers are still counted", callers)
			}
		})
	}
}

func TestAnOrderThatHasEndedNeverReceivesASession(t *testing.T) {
	ended, end := context.WithCancel(context.Background())
	end()
	for range 100 {
		if release, err := lockedWithin(t, ended, "ended"); !errors.Is(err, context.Canceled) || release != nil {
			t.Fatalf("an order that had ended received %v", err)
		}
	}
	if callers := callersOf("ended"); callers != 0 {
		t.Fatalf("%d callers are still counted", callers)
	}
	release, err := lockedWithin(t, context.Background(), "ended")
	if err != nil {
		t.Fatalf("the session stayed locked: %v", err)
	}
	release()
}

func TestASessionIsOnlyReleasedByItsOwner(t *testing.T) {
	first := Lock("claude", "workspace", "owner")
	next := make(chan func(), 1)
	go func() { next <- Lock("claude", "workspace", "owner") }()
	untilCallers(t, "owner", 2)
	first()
	second := <-next
	first()
	order, end := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer end()
	if _, err := lockedWithin(t, order, "owner"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an earlier owner released the session of the next one: %v", err)
	}
	second()
	if callers := callersOf("owner"); callers != 0 {
		t.Fatalf("%d callers are still counted", callers)
	}
}
