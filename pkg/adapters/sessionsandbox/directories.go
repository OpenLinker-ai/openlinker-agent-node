package sessionsandbox

import (
	"cmp"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
)

const (
	dataName         = "data"
	workspaceName    = "workspace"
	temporaryName    = "t"
	temporaryRandom  = 6
	ownerPermissions = fs.FileMode(0o700)
	namesAtOnce      = 128
)

var (
	errReplaced   = errors.New("a directory of the session was replaced")
	makeDirectory = os.Mkdir
	openPlace     = os.OpenRoot
	openDirectory = func(parent *os.Root, name string) (*os.Root, error) { return parent.OpenRoot(name + "/.") }
)

type openedDirectory struct {
	path string
	root *os.Root
}

func privateDirectory(parent, name string) (string, error) {
	path := filepath.Join(parent, name)
	return path, requirePrivate(os.Mkdir(path, ownerPermissions), func() (fs.FileInfo, error) { return os.Lstat(path) })
}

func privateDirectoryInside(parent *os.Root, name string) error {
	return requirePrivate(parent.Mkdir(name, ownerPermissions), func() (fs.FileInfo, error) { return parent.Lstat(name) })
}

func requirePrivate(created error, inspect func() (fs.FileInfo, error)) error {
	if created != nil && !errors.Is(created, fs.ErrExist) {
		return errors.New("cannot create private session directory")
	}
	found, err := inspect()
	if !ownDirectory(found, err) || found.Mode().Perm()&0o077 != 0 {
		return errors.New("session directory must be owner-only, owned by Node and not a symlink")
	}
	return nil
}

func ownedDirectory(path string) bool { return ownDirectory(os.Lstat(path)) }

func ownDirectory(found fs.FileInfo, err error) bool {
	return err == nil && found.IsDir() && providersession.OwnedByCurrentUser(found)
}

func makePrivate(parent *os.Root, name string) {
	if found, err := parent.Lstat(name); errors.Is(err, fs.ErrNotExist) || err == nil && !found.IsDir() {
		return
	}
	clearProtectionInside(parent, name)
	if found, err := parent.Lstat(name); err == nil && found.IsDir() {
		_ = parent.Chmod(name, ownerPermissions)
	}
}

func openStrictly(parent *os.Root, name string) (*os.Root, error) {
	found, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	inside, err := openDirectory(parent, name)
	if err != nil {
		return nil, err
	}
	return requireSame(found, inside)
}

func requireSame(found fs.FileInfo, inside *os.Root) (*os.Root, error) {
	if !sameDirectory(found, inside) {
		return nil, errors.Join(errReplaced, inside.Close())
	}
	return inside, nil
}

func sameDirectory(found fs.FileInfo, opened *os.Root) bool {
	own, err := opened.Stat(".")
	return err == nil && os.SameFile(found, own)
}

func openOwn(path string) (openedDirectory, error) {
	found, err := os.Lstat(path)
	if !ownDirectory(found, err) {
		return openedDirectory{}, cmp.Or(err, errReplaced)
	}
	root, err := openPlace(path + "/.")
	if err == nil {
		root, err = requireSame(found, root)
	}
	return openedDirectory{path: path, root: root}, err
}

func newTemporaryDirectory(parent string) (openedDirectory, error) {
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return openedDirectory{}, err
	}
	for {
		path := filepath.Join(parent, "olns-"+rand.Text()[:temporaryRandom])
		if err := makeDirectory(path, ownerPermissions); errors.Is(err, fs.ErrExist) {
			continue
		} else if err != nil {
			return openedDirectory{}, err
		}
		created, err := openOwn(path)
		if err == nil {
			if err = requireEmpty(created.root); err == nil {
				err = created.root.Mkdir(temporaryName, ownerPermissions)
			}
			if err == nil {
				return created, nil
			}
			_ = errors.Join(created.removeItself(), created.root.Close())
		} else if !errors.Is(err, errReplaced) {
			_ = syscall.Rmdir(path)
		}
		return openedDirectory{}, err
	}
}

func requireEmpty(directory *os.Root) error {
	listing, err := directory.Open(".")
	if err != nil {
		return err
	}
	defer listing.Close()
	if _, err := listing.Readdirnames(1); !errors.Is(err, io.EOF) {
		return errors.New("a new directory is not empty")
	}
	return nil
}

func (owned ownedSession) prepareDirectories() error {
	if err := privateDirectoryInside(owned.directory, dataName); err != nil {
		return err
	}
	data, err := openStrictly(owned.directory, dataName)
	if err != nil {
		return err
	}
	defer data.Close()
	for _, name := range []string{workspaceName, "home", "codex", "claude", "tmp"} {
		makePrivate(data, name)
		if err := privateDirectoryInside(data, name); err != nil {
			return err
		}
	}
	return nil
}

func (owned ownedSession) openWorkspace() (*os.Root, error) {
	data, err := openStrictly(owned.directory, dataName)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	makePrivate(data, workspaceName)
	return openStrictly(data, workspaceName)
}

func (s *Session) OpenWorkspace() (*os.Root, error) {
	workspace, err := s.openWorkspace()
	if err != nil {
		return nil, s.failed("cannot open the workspace of a session")
	}
	return workspace, nil
}

func (s *Session) RemoveFromWorkspace(name string) error {
	return untilRemoved(func() error {
		workspace, err := s.openWorkspace()
		if err != nil {
			return s.settled(err)
		}
		defer workspace.Close()
		return s.settled(removeInside(workspace, name))
	})
}

func (s *Session) ReopenInWorkspace(name string) {
	workspace, err := s.openWorkspace()
	if err != nil {
		return
	}
	defer workspace.Close()
	makePrivate(workspace, name)
}
