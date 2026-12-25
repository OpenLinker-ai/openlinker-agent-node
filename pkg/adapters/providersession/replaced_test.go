//go:build darwin || linux

package providersession

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func openDirectory(t *testing.T, path string) *os.Root {
	t.Helper()
	directory, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	return directory
}

func directoryState(t *testing.T, path string) []string {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	state := []string{info.ModTime().String()}
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(path, entry.Name()))
		info, infoErr := entry.Info()
		if err := errors.Join(err, infoErr); err != nil {
			t.Fatal(err)
		}
		state = append(state, fmt.Sprintf("%s %s %s %s", entry.Name(), info.Mode(), info.ModTime(), raw))
	}
	return state
}

func replaceDirectory(t *testing.T, path, removal string) {
	t.Helper()
	old, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	if removal == "moved away" {
		err = os.Rename(path, path+".moved")
	} else {
		err = os.RemoveAll(path)
	}
	if err := errors.Join(err, os.Mkdir(path, 0o700)); err != nil {
		t.Fatal(err)
	}
	seedStore(t, filepath.Join(path, "sessions.json"), "next")
	for _, entry := range old {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			if err := os.WriteFile(filepath.Join(path, entry.Name()), []byte("of the next owner"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	yesterday := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(path, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
}

func TestADirectoryThatTookThePlaceIsNeverTouched(t *testing.T) {
	for use, confirmations := range map[string]int{"read": 2, "leave": 2, "change": 3} {
		for _, removal := range []string{"moved away", "deleted"} {
			for moment := 1; moment <= confirmations; moment++ {
				t.Run(fmt.Sprintf("%s, %s after confirmation %d", use, removal, moment), func(t *testing.T) {
					path, asked := filepath.Join(t.TempDir(), "session"), 0
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
					seedStore(t, filepath.Join(path, "sessions.json"), "old")
					var next []string
					file := File{Path: filepath.Join(path, "sessions.json"), Directory: openDirectory(t, path), Owned: func() error {
						if asked++; asked > moment {
							return errAnotherOwner
						}
						if asked == moment {
							replaceDirectory(t, path, removal)
							next = directoryState(t, path)
						}
						return nil
					}}
					_, err := useStore(file, use)
					if moment < confirmations && !errors.Is(err, errAnotherOwner) || err != nil && !errors.Is(err, errAnotherOwner) {
						t.Errorf("the loss was reported as %v", err)
					}
					if after := directoryState(t, path); !reflect.DeepEqual(after, next) {
						t.Errorf("the directory of the next owner was changed from %q to %q", next, after)
					}
				})
			}
		}
	}
}

func TestAFileIsReachedThroughItsOpenDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	seedStore(t, filepath.Join(path, "sessions.json"), "old")
	file := File{Path: filepath.Join(path, "sessions.json"), Directory: openDirectory(t, path)}
	replaceDirectory(t, path, "moved away")
	if id, err := useStore(file, "read"); err != nil || id != "old" {
		t.Errorf("read %q: %v", id, err)
	}
	if _, err := useStore(file, "change"); err != nil {
		t.Error(err)
	}
	if moved, next := Read(filepath.Join(path+".moved", "sessions.json")).Sessions["key"].SessionID, Read(file.Path).Sessions["key"].SessionID; moved != "new" || next != "next" {
		t.Errorf("the opened directory holds %q, the one that took its place %q", moved, next)
	}
}

func TestADeletedDirectoryDoesNotComeBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	file := File{Path: filepath.Join(path, "sessions.json"), Directory: openDirectory(t, path)}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := useStore(file, "change"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a directory that went away unnoticed was reported as %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the directory came back: %v", err)
	}
}

func TestAFileIsReadAndChangedByItsOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "sessions.json")
	if err := (File{Path: path}).Update(rememberNew); err != nil {
		t.Fatal(err)
	}
	directory := openDirectory(t, filepath.Dir(path))
	for name, file := range map[string]File{
		"by its path":       {Path: path},
		"with an owner":     {Path: path, Owned: func() error { return nil }},
		"in its directory":  {Path: path, Directory: directory, Owned: func() error { return nil }},
		"and without owner": {Path: path, Directory: directory},
	} {
		if err := file.Update(func(store *Store) bool { store.Sessions[name] = Record{SessionID: name}; return true }); err != nil {
			t.Fatal(err)
		}
		if store, err := file.Load(); err != nil || store.Sessions[name].SessionID != name || Read(path).Sessions[name].SessionID != name {
			t.Errorf("%s: %+v %v", name, store, err)
		}
	}
	if state := directoryState(t, filepath.Dir(path)); len(state) != 2 {
		t.Errorf("files were left behind: %q", state)
	}
}
