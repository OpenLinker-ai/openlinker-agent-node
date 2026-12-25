package sessionsandbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/privatefile"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
)

const (
	lockName        = "session.lock"
	temporaryPrefix = ".openlinker-"
)

var (
	errSessionGone = fmt.Errorf("%w: the session was removed or another one took its place", providerprocess.ErrSandboxCleanup)
	acquireLock    = appfiles.AcquireLock
	holdsLock      = (*appfiles.Lock).Current
	orders         sync.Map
)

type workingOrder struct{ context.Context }

type ownedSession struct {
	control   string
	directory *os.Root
	lock      *appfiles.Lock
	order     *workingOrder
}

func takeSession(control string) (ownedSession, error) {
	opened, err := openOwn(control)
	if err != nil {
		return ownedSession{}, err
	}
	lock, err := acquireLock(filepath.Join(control, lockName))
	if err != nil {
		_ = opened.root.Close()
		return ownedSession{}, err
	}
	owned := ownedSession{control: control, directory: opened.root, lock: lock}
	if present, err := owned.directory.Lstat(lockName); err != nil || !lock.Holds(present) || owned.confirm() != nil {
		_ = owned.release()
		return ownedSession{}, errSessionGone
	}
	return owned, nil
}

func inUseOrGone(err error) bool {
	return errors.Is(err, appfiles.ErrLockBusy) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, errReplaced) || errors.Is(err, errSessionGone)
}

func (owned ownedSession) path(name string) string { return filepath.Join(owned.control, name) }

func (owned ownedSession) confirm() error {
	if holdsLock(owned.lock, owned.path(lockName)) {
		return nil
	}
	return errSessionGone
}

func (owned ownedSession) settled(err error) error { return cmp.Or(owned.confirm(), err) }

func (owned ownedSession) failed(reason string) error { return owned.settled(errors.New(reason)) }

func (owned ownedSession) create(name string) error {
	file, err := owned.directory.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

func (owned ownedSession) write(name string, content []byte) error {
	if found, err := owned.directory.Lstat(name); err == nil && !found.Mode().IsRegular() {
		return errors.New("destination is not a regular file")
	}
	return privatefile.Replace(owned.directory, name, temporaryPrefix, content, owned.confirm)
}

func (owned ownedSession) writeJSON(name string, value any) error {
	content, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return owned.write(name, append(content, '\n'))
}

func (owned ownedSession) release() error {
	orders.CompareAndDelete(owned.control, owned.order)
	return errors.Join(owned.directory.Close(), owned.lock.Release())
}

func (s *Session) Confirm() error { return s.confirm() }

func (s *Session) StoredConversation() providersession.File {
	return providersession.File{Path: s.Store(), Directory: s.directory, Owned: s.confirm}
}
