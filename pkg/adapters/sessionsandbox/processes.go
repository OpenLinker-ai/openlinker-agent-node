package sessionsandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const clientRecordName = "client.json"

var terminateSandboxed = providerprocess.TerminateSandboxed

func workspacePath(data string) string { return filepath.Join(data, workspaceName) }

func (owned ownedSession) processScope() providerprocess.SandboxScope {
	return providerprocess.SandboxScope{Writable: workspacePath(owned.path(dataName)), Hidden: owned.path(lockName), Lock: owned.lock}
}

func (owned ownedSession) stopProcesses() (stopped bool, err error) {
	client, clientErr := owned.stopRecordedClient()
	commands, commandsErr := terminateSandboxed(context.Background(), owned.processScope())
	if err := errors.Join(clientErr, commandsErr, owned.confirm()); err != nil {
		return false, fmt.Errorf("native session still has processes from an earlier run: %w", err)
	}
	if err := owned.directory.Remove(clientRecordName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, owned.failed("cannot remove the record of an ended client")
	}
	return client || commands > 0, nil
}

func (owned ownedSession) stopRecordedClient() (bool, error) {
	raw, err := owned.directory.ReadFile(clientRecordName)
	if gone := owned.confirm(); gone != nil {
		return false, gone
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	var record providerprocess.ProcessRecord
	if err != nil {
		return false, errors.New("cannot read the record of an earlier client")
	}
	if json.Unmarshal(raw, &record) != nil {
		return false, nil
	}
	return providerprocess.TerminateRecorded(record)
}

func StopLeftovers(ctx context.Context, c Config) (int, error) {
	root, names, err := storedDirectories(c)
	if err != nil {
		return 0, err
	}
	stopped, failures := 0, error(nil)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return stopped, errors.Join(failures, err)
		}
		if !sessionDirectoryName(name) {
			continue
		}
		left, err := stopLeftovers(filepath.Join(root, name))
		failures = errors.Join(failures, err)
		if left {
			stopped++
		}
	}
	return stopped, failures
}

func stopLeftovers(control string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(control, clientRecordName)); err != nil || !ownedDirectory(control) {
		return false, nil
	}
	stored, err := lockStoredSession(control)
	if stored == nil || err != nil {
		return false, err
	}
	defer stored.release()
	return stored.stopProcesses()
}

func (s *Session) ProcessScope() providerprocess.SandboxScope { return s.processScope() }

func (s *Session) RecognizesProcesses() (bool, error) {
	return providerprocess.SandboxRecognized(s.ProcessScope())
}

func (s *Session) StopProcesses() error {
	_, err := s.stopProcesses()
	return err
}

func (s *Session) RecordClient(process *os.Process) error {
	record, err := providerprocess.RecordProcess(process.Pid)
	if errors.Is(err, providerprocess.ErrProcessEnded) {
		return nil
	}
	if err == nil {
		err = s.writeJSON(clientRecordName, record)
	}
	if err != nil {
		err = errors.New("cannot record the client of a session")
	}
	return s.settled(err)
}
