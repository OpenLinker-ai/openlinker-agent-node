// Package providersession owns the shared private session-file format and cursor
// mechanics. Products retain mode, generation, continuation and history policy.
package providersession

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/privatefile"
)

type Store struct {
	Sessions map[string]Record `json:"sessions"`
}

type Record struct {
	SessionID            string   `json:"session_id"`
	SessionKeyHash       string   `json:"session_key_hash"`
	Workspace            string   `json:"workspace"`
	ClientMode           string   `json:"client_mode,omitempty"`
	ClientModeGeneration uint64   `json:"client_mode_generation,omitempty"`
	HistorySeen          []string `json:"history_seen,omitempty"`
	UpdatedAt            string   `json:"updated_at"`
}

var storeMu sync.Mutex

func Path(configured, provider, workspace string) string {
	if value := strings.TrimSpace(configured); value != "" {
		return value
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(cacheDir) == "" {
		cacheDir = os.TempDir()
	}
	sum := sha256.Sum256([]byte(filepath.Clean(workspace)))
	return filepath.Join(cacheDir, "openlinker", "session-map", provider+"-"+hex.EncodeToString(sum[:8])+".json")
}

func Key(provider, workspace, sessionKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(provider) + "\x00" + filepath.Clean(workspace) + "\x00" + strings.TrimSpace(sessionKey)))
	return hex.EncodeToString(sum[:])
}

func KeyHash(provider, workspace, sessionKey string) string {
	return Key(provider, workspace, sessionKey)[:24]
}

func emptyStore() Store { return Store{Sessions: map[string]Record{}} }

func (file File) read() Store {
	directory, name := file.place()
	info, err := directory.Lstat(name)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !OwnedByCurrentUser(info) || info.Size() > MaxStoreBytes {
		return emptyStore()
	}
	content, err := directory.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return emptyStore()
	}
	defer content.Close()
	opened, err := content.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Mode().Perm()&0o077 != 0 || !OwnedByCurrentUser(opened) {
		return emptyStore()
	}
	raw, err := io.ReadAll(io.LimitReader(content, MaxStoreBytes+1))
	if err != nil || len(raw) > MaxStoreBytes {
		return emptyStore()
	}
	store := emptyStore()
	if err := json.Unmarshal(raw, &store); err != nil || store.Sessions == nil {
		return emptyStore()
	}
	return store
}

func (file File) write(store Store) error {
	if file.Directory == nil {
		if err := os.MkdirAll(filepath.Dir(file.Path), 0o700); err != nil {
			return err
		}
	}
	directory, name := file.place()
	if info, err := directory.Lstat(name); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !OwnedByCurrentUser(info)) {
		return errors.New("provider session store must be an owner-only regular non-symlink file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	if len(raw) > MaxStoreBytes {
		return errors.New("provider session store exceeds size limit")
	}
	return privatefile.Replace(directory, name, ".sessions-", raw, file.confirm)
}

const MaxStoreBytes = 8 << 20

type sessionLockEntry struct {
	held chan struct{}
	refs int
}

var sessionLocks = struct {
	sync.Mutex
	entries map[string]*sessionLockEntry
}{entries: map[string]*sessionLockEntry{}}

func joinSession(key string) *sessionLockEntry {
	sessionLocks.Lock()
	defer sessionLocks.Unlock()
	entry := sessionLocks.entries[key]
	if entry == nil {
		entry = &sessionLockEntry{held: make(chan struct{}, 1)}
		sessionLocks.entries[key] = entry
	}
	entry.refs++
	return entry
}

func leaveSession(key string, entry *sessionLockEntry) {
	sessionLocks.Lock()
	defer sessionLocks.Unlock()
	entry.refs--
	if entry.refs == 0 {
		delete(sessionLocks.entries, key)
	}
}

func Lock(provider, workspace, sessionKey string) func() {
	release, _ := LockContext(context.Background(), provider, workspace, sessionKey)
	return release
}

func LockContext(ctx context.Context, provider, workspace, sessionKey string) (release func(), err error) {
	key := Key(provider, workspace, sessionKey)
	entry := joinSession(key)
	select {
	case <-ctx.Done():
		leaveSession(key, entry)
		return nil, ctx.Err()
	case entry.held <- struct{}{}:
	}
	release = sync.OnceFunc(func() {
		<-entry.held
		leaveSession(key, entry)
	})
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

type File struct {
	Path      string
	Directory *os.Root
	Owned     func() error
}

type storage interface {
	privatefile.Directory
	Lstat(name string) (os.FileInfo, error)
}

type anywhere struct{}

func (anywhere) Lstat(path string) (os.FileInfo, error) { return os.Lstat(path) }

func (anywhere) OpenFile(path string, flag int, mode os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag, mode)
}

func (anywhere) Rename(from, to string) error { return ReplaceAtomic(from, to) }

func (anywhere) Remove(path string) error { return os.Remove(path) }

func (file File) place() (directory storage, name string) {
	if file.Directory == nil {
		return anywhere{}, file.Path
	}
	return file.Directory, filepath.Base(file.Path)
}

func (file File) confirm() error {
	if file.Owned == nil {
		return nil
	}
	return file.Owned()
}

func (file File) load() (Store, error) {
	if err := file.confirm(); err != nil {
		return emptyStore(), err
	}
	store := file.read()
	if err := file.confirm(); err != nil {
		return emptyStore(), err
	}
	return store, nil
}

func (file File) Load() (Store, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	return file.load()
}

func (file File) Update(edit func(*Store) bool) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	current, err := file.load()
	if err != nil || !edit(&current) {
		return err
	}
	if err := file.write(current); err != nil {
		return cmp.Or(file.confirm(), err)
	}
	return nil
}

// Read returns an isolated snapshot. Invalid, legacy-incompatible or unsafe files
// retain the existing fail-closed empty-store behavior without rewriting them.
func Read(path string) Store {
	store, _ := File{Path: path}.Load()
	return store
}

// Update serializes the existing read/modify/atomic-replace transaction. edit
// operates on a private snapshot and returns false to leave the file untouched.
// Callers decide product policy; edit must not call Read or Update recursively.
func Update(path string, edit func(*Store) bool) error { return File{Path: path}.Update(edit) }
