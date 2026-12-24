package appfiles

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockReportsWhenItsFileWasReplaced(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "session.lock")
	lock, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if !lock.Current(path) {
		t.Fatal("a fresh lock must refer to its own path")
	}
	if err := os.Rename(path, filepath.Join(directory, "moved.lock")); err != nil {
		t.Skipf("this platform keeps a locked file in place: %v", err)
	}
	if lock.Current(path) {
		t.Fatal("a missing lock file was reported as current")
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if lock.Current(path) {
		t.Fatal("a replacement lock file was reported as current")
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if lock.Current(path) || (*Lock)(nil).Current(path) {
		t.Fatal("a released lock was reported as current")
	}
}

func TestALockKnowsItsFileWhereverItIsSeen(t *testing.T) {
	directory := t.TempDir()
	path, other := filepath.Join(directory, "session.lock"), filepath.Join(directory, "other.lock")
	lock, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	own, ownErr := root.Lstat("session.lock")
	foreign, foreignErr := root.Lstat("other.lock")
	if ownErr != nil || foreignErr != nil {
		t.Fatal(ownErr, foreignErr)
	}
	if !lock.Holds(own) || lock.Holds(foreign) {
		t.Fatalf("own file held: %t, another one: %t", lock.Holds(own), lock.Holds(foreign))
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if lock.Holds(own) || (*Lock)(nil).Holds(own) {
		t.Fatal("a released lock still holds its file")
	}
}
