package sessionsandbox

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const (
	removalLimit    = 2 * time.Second
	removalPause    = 20 * time.Millisecond
	maxRemovalDepth = 32
)

var (
	errPlaceTaken  = fmt.Errorf("%w: something else took the place of a directory that was being removed", providerprocess.ErrSandboxCleanup)
	emptyDirectory = removeContents
)

type removal struct {
	top   *os.Root
	kept  string
	moved bool
}

func untilRemoved(remove func() error) error {
	for deadline := time.Now().Add(removalLimit); ; time.Sleep(removalPause) {
		err := remove()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || errors.Is(err, providerprocess.ErrSandboxCleanup) {
			return errors.Join(errors.New("cannot remove private session files"), err)
		}
	}
}

func (directory openedDirectory) remove(last string) error {
	return untilRemoved(func() error { return cmp.Or(directory.empty(last), directory.removeItself()) })
}

func (directory openedDirectory) empty(last string) error {
	if err := emptyDirectory(directory.root, last); err != nil || last == "" {
		return err
	}
	return removeInside(directory.root, last)
}

func (directory openedDirectory) removeItself() error {
	found, err := os.Lstat(directory.path)
	if err == nil && !sameDirectory(found, directory.root) {
		return errPlaceTaken
	}
	if err == nil {
		err = syscall.Rmdir(directory.path)
	}
	return unlessGone(err)
}

func unlessGone(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func removeInside(parent *os.Root, name string) error {
	top, err := openForRemoval(parent, name)
	if top == nil {
		return err
	}
	defer top.Close()
	return cmp.Or(removeContents(top, ""), parent.Remove(name))
}

func removeContents(top *os.Root, kept string) error {
	tree := &removal{top: top, kept: kept}
	for again := true; again; again = tree.moved {
		tree.moved = false
		if err := tree.empty(top, "", 0); err != nil {
			return err
		}
	}
	return nil
}

func (tree *removal) empty(directory *os.Root, path string, depth int) error {
	listing, err := directory.Open(".")
	if err != nil {
		return unlessGone(err)
	}
	defer listing.Close()
	for {
		names, readErr := listing.Readdirnames(namesAtOnce)
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, fs.ErrNotExist) {
			return err
		}
		if readErr != nil {
			return cmp.Or(err, readErr)
		}
		for _, name := range names {
			if depth > 0 || name != tree.kept {
				err = cmp.Or(err, tree.remove(directory, filepath.Join(path, name), depth+1))
			}
		}
	}
}

func (tree *removal) remove(parent *os.Root, path string, depth int) error {
	name := filepath.Base(path)
	directory, err := openForRemoval(parent, name)
	if directory == nil {
		return err
	}
	defer directory.Close()
	if depth > maxRemovalDepth {
		tree.moved = true
		return tree.top.Rename(path, rand.Text())
	}
	return cmp.Or(tree.empty(directory, path, depth), parent.Remove(name))
}

func openForRemoval(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Remove(name); err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	clearProtectionInside(parent, name)
	found, err := parent.Lstat(name)
	if err != nil || !found.IsDir() {
		return nil, cmp.Or(err, parent.Remove(name))
	}
	if found.Mode().Perm() != ownerPermissions {
		if err := parent.Chmod(name, ownerPermissions); err != nil {
			return nil, err
		}
	}
	directory, err := openDirectory(parent, name)
	if err != nil {
		return nil, err
	}
	return requireSame(found, directory)
}
