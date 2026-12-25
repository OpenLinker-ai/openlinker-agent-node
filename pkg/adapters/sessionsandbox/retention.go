package sessionsandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	recordName      = "retention.json"
	recordFormat    = "openlinker.agent-node.session.v1"
	maxRecordBytes  = 4096
	expiredPrefix   = ".expired-"
	retirementBytes = 16
)

var renameDirectory = os.Rename

type MaintenanceReport struct {
	Removed    int
	Unrecorded int
}

type retentionRecord struct {
	Format        string `json:"format"`
	Owner         string `json:"owner"`
	UnusedSeconds int64  `json:"remove_after_unused_seconds"`
}

func (c Config) retentionRecord() retentionRecord {
	record := retentionRecord{Format: recordFormat, UnusedSeconds: int64(c.Retention / time.Second)}
	if c.DataDir != "" {
		digest := sha256.Sum256([]byte(c.DataDir))
		record.Owner = hex.EncodeToString(digest[:])
	}
	return record
}

func (record retentionRecord) text() string {
	raw, _ := json.MarshalIndent(record, "", "  ")
	return string(raw) + "\n"
}

func (record retentionRecord) usable() bool {
	return record.Format == recordFormat && record.UnusedSeconds >= 0 && (record.Owner == "" || encodes(record.Owner, sha256.Size))
}

func (c Config) retentionChanged(stored retentionRecord) bool {
	current := c.retentionRecord()
	return current.Owner != "" && stored.Owner == current.Owner && stored != current
}

func Maintain(ctx context.Context, c Config) (MaintenanceReport, error) {
	return maintain(ctx, c, time.Now())
}

func maintain(ctx context.Context, c Config, now time.Time) (MaintenanceReport, error) {
	report := MaintenanceReport{}
	root, names, err := storedDirectories(c)
	if err != nil {
		return report, err
	}
	var failures error
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return report, errors.Join(failures, err)
		}
		retired := retiredDirectoryName(name)
		if retired || sessionDirectoryName(name) {
			failures = errors.Join(failures, report.maintain(filepath.Join(root, name), retired, c, now))
		}
	}
	return report, failures
}

func storedDirectories(c Config) (root string, names []string, err error) {
	if err := c.Validate(); err != nil {
		return "", nil, err
	}
	if !c.Enabled() {
		return "", nil, nil
	}
	if _, err := os.Lstat(c.Root); errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil
	}
	if root, err = privateRoot(c.Root); err != nil {
		return "", nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", nil, errors.New("cannot list stored sessions")
	}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return root, names, nil
}

func (report *MaintenanceReport) maintain(path string, retired bool, c Config, now time.Time) error {
	if !ownedDirectory(path) {
		return nil
	}
	record, unused, recorded := lookAt(path, now)
	switch {
	case !recorded:
		if ownedDirectory(path) {
			report.Unrecorded++
		}
		return nil
	case retired:
		return removeLeftover(path)
	case c.retentionChanged(record):
		return changeRetention(path, c)
	case c.Retention == 0 || !record.expired(unused):
		return nil
	}
	removed, err := expireSession(path, now)
	if removed {
		report.Removed++
	}
	return err
}

func changeRetention(control string, c Config) error {
	stored, err := lockStoredSession(control)
	if stored == nil || err != nil {
		return err
	}
	defer stored.release()
	if record, recorded := readRecord(stored.directory); !recorded || !c.retentionChanged(record) {
		return nil
	}
	return stored.recordUse(c)
}

func expireSession(control string, now time.Time) (bool, error) {
	stored, err := lockStoredSession(control)
	if stored == nil || err != nil {
		return false, err
	}
	defer stored.release()
	record, recorded := readRecord(stored.directory)
	if !recorded || !record.expired(unusedSince(stored.directory, now)) {
		return false, nil
	}
	if ownDirectory(stored.directory.Lstat(workspacePath(dataName))) {
		if _, err := stored.stopProcesses(); err != nil {
			return false, err
		}
	}
	retired, err := stored.retire()
	if err != nil {
		return false, err
	}
	return true, stored.removeRetired(retired)
}

func removeLeftover(path string) error {
	leftover, err := openOwn(path)
	if err != nil {
		return unlessGone(err)
	}
	defer leftover.root.Close()
	if _, recorded := readRecord(leftover.root); !recorded {
		return nil
	}
	return leftover.remove(recordName)
}

func lockStoredSession(control string) (*ownedSession, error) {
	stored, err := takeSession(control)
	if inUseOrGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot inspect a stored session")
	}
	return &stored, nil
}

func (owned ownedSession) retire() (string, error) {
	random := make([]byte, retirementBytes)
	_, _ = rand.Read(random)
	unique := "-" + hex.EncodeToString(random)
	retired := filepath.Join(filepath.Dir(owned.control), expiredPrefix+filepath.Base(owned.control)+unique)
	if err := owned.confirm(); err != nil {
		return "", err
	}
	if err := renameDirectory(owned.control, retired); err != nil {
		return "", owned.failed("cannot retire a stored session")
	}
	if moved, err := os.Lstat(retired); err == nil && !sameDirectory(moved, owned.directory) {
		if renameDirectory(retired, owned.control) != nil {
			_ = renameDirectory(retired, owned.control+unique)
		}
		return "", errSessionGone
	}
	return retired, nil
}

func (owned ownedSession) removeRetired(path string) error {
	return openedDirectory{path: path, root: owned.directory}.remove(recordName)
}

func encodes(text string, size int) bool {
	raw, err := hex.DecodeString(text)
	return err == nil && len(raw) == size && hex.EncodeToString(raw) == text
}

func sessionDirectoryName(name string) bool { return encodes(name, sha256.Size) }

func retiredDirectoryName(name string) bool {
	rest, retired := strings.CutPrefix(name, expiredPrefix)
	session, random, complete := strings.Cut(rest, "-")
	return retired && complete && sessionDirectoryName(session) && encodes(random, retirementBytes)
}

func lookAt(control string, now time.Time) (record retentionRecord, unused time.Duration, recorded bool) {
	directory, err := os.OpenRoot(control + "/.")
	if err != nil {
		return retentionRecord{}, 0, false
	}
	defer directory.Close()
	record, recorded = readRecord(directory)
	return record, unusedSince(directory, now), recorded
}

func unusedSince(directory *os.Root, now time.Time) time.Duration {
	info, err := directory.Stat(".")
	if err != nil {
		return 0
	}
	return now.Sub(info.ModTime())
}

func (record retentionRecord) expired(unused time.Duration) bool {
	return record.UnusedSeconds > 0 && int64(unused/time.Second) >= record.UnusedSeconds
}

func readRecord(directory *os.Root) (retentionRecord, bool) {
	if info, err := directory.Lstat(recordName); err != nil || !info.Mode().IsRegular() || info.Size() > maxRecordBytes {
		return retentionRecord{}, false
	}
	var record retentionRecord
	raw, err := directory.ReadFile(recordName)
	if err != nil || json.Unmarshal(raw, &record) != nil || string(raw) != record.text() || !record.usable() {
		return retentionRecord{}, false
	}
	return record, true
}

func (owned ownedSession) recordUse(c Config) error {
	var err error
	if stored, recorded := readRecord(owned.directory); recorded && stored == c.retentionRecord() {
		now := time.Now()
		err = owned.directory.Chtimes(".", now, now)
	} else {
		err = owned.write(recordName, []byte(c.retentionRecord().text()))
	}
	if err != nil {
		err = errors.New("cannot record the last use of a session")
	}
	return owned.settled(err)
}

func (s *Session) Discard() error {
	if s == nil || s.lock == nil {
		return nil
	}
	retired, err := s.retire()
	if err == nil {
		err = s.removeRetired(retired)
	}
	err = errors.Join(err, s.removeTemporaryFiles(), s.release())
	s.lock = nil
	if err != nil {
		return fmt.Errorf("discard session: %w", err)
	}
	return nil
}
