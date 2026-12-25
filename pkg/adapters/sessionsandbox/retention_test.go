package sessionsandbox

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
)

const day = 24 * time.Hour

var retiredEnding = "-" + strings.Repeat("0a", 16)

func retainedSession(t *testing.T, c Config, scope string) (control, memory string) {
	t.Helper()
	session, err := OpenClient(context.Background(), c, scope)
	if err != nil {
		t.Fatal(err)
	}
	memory = filepath.Join(session.Workspace(), "memory")
	if err := errors.Join(os.WriteFile(memory, []byte(scope), 0o600), session.Close()); err != nil {
		t.Fatal(err)
	}
	return session.control, memory
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func retentionConfig(t *testing.T) Config {
	c := configForTest(t)
	c.DataDir = "/state/first"
	c.Retention = 30 * day
	return c
}

func leaveUnused(t *testing.T, control string, unused time.Duration) {
	t.Helper()
	used := time.Now().Add(-unused)
	if err := os.Chtimes(control, used, used); err != nil {
		t.Fatal(err)
	}
}

func requireRecentUse(t *testing.T, control string) {
	t.Helper()
	info, err := os.Stat(control)
	if err != nil {
		t.Fatal(err)
	}
	if unused := time.Since(info.ModTime()); unused > time.Minute {
		t.Fatalf("the last use is %s ago", unused)
	}
}

func contents(t *testing.T, root string) map[string]string {
	t.Helper()
	found := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		value := info.Mode().String()
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += string(raw)
		}
		name, err := filepath.Rel(root, path)
		found[name] = value
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func requireContents(t *testing.T, root string, want map[string]string) {
	t.Helper()
	got := contents(t, root)
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s changed from %q to %q", name, value, got[name])
		}
	}
	for name := range got {
		if _, known := want[name]; !known {
			t.Errorf("%s was created", name)
		}
	}
}

func retireSession(t *testing.T, control string) string {
	t.Helper()
	stored, err := lockStoredSession(control)
	if stored == nil || err != nil {
		t.Fatalf("the session is in use: %v", err)
	}
	retired, err := stored.retire()
	if err := errors.Join(err, stored.release()); err != nil {
		t.Fatal(err)
	}
	return retired
}

func requireMaintenance(t *testing.T, c Config, want MaintenanceReport) {
	t.Helper()
	report, err := Maintain(context.Background(), c)
	if err != nil || report != want {
		t.Fatalf("maintenance = %+v %v, want %+v", report, err, want)
	}
}

func TestMaintenanceRemovesOnlyExpiredSessions(t *testing.T) {
	c := retentionConfig(t)
	old, _ := retainedSession(t, c, "old")
	recent, memory := retainedSession(t, c, "recent")
	leaveUnused(t, old, 31*day)
	leaveUnused(t, recent, 29*day)
	requireMaintenance(t, c, MaintenanceReport{Removed: 1})
	if exists(old) || !exists(memory) {
		t.Fatal("wrong session removed")
	}
	if entries, err := os.ReadDir(c.Root); err != nil || len(entries) != 1 {
		t.Fatalf("maintenance left partial data: %v %v", entries, err)
	}
}

func TestMaintenanceLeavesEverythingElseUnchanged(t *testing.T) {
	c := retentionConfig(t)
	own, _ := retainedSession(t, c, "own")
	leaveUnused(t, own, 31*day)
	outside := t.TempDir()
	unrecorded := []string{strings.Repeat("ab", 32), expiredPrefix + strings.Repeat("cd", 32) + retiredEnding}
	for _, name := range append([]string{"backups", expiredPrefix + "archive", expiredPrefix + strings.Repeat("ef", 32), expiredPrefix + "-1", strings.Repeat("CE", 32)}, unrecorded...) {
		directory := filepath.Join(c.Root, name, "data", "workspace")
		if err := errors.Join(os.MkdirAll(directory, 0o700), os.WriteFile(filepath.Join(directory, "important"), []byte("keep"), 0o600)); err != nil {
			t.Fatal(err)
		}
		leaveUnused(t, filepath.Join(c.Root, name), 3650*day)
	}
	for _, name := range []string{strings.Repeat("ba", 32), expiredPrefix + strings.Repeat("dc", 32) + retiredEnding} {
		if err := os.Mkdir(filepath.Join(c.Root, name), 0o700); err != nil {
			t.Fatal(err)
		}
		unrecorded = append(unrecorded, name)
	}
	if err := errors.Join(
		os.WriteFile(filepath.Join(c.Root, "notes"), []byte("operator file"), 0o600),
		os.WriteFile(filepath.Join(outside, "important"), []byte("keep"), 0o600),
		os.Symlink(outside, filepath.Join(c.Root, strings.Repeat("a", 64))),
		os.Symlink(outside, filepath.Join(c.Root, expiredPrefix+strings.Repeat("a", 64)+retiredEnding)),
	); err != nil {
		t.Fatal(err)
	}
	before, elsewhere := contents(t, c.Root), contents(t, outside)
	maps.DeleteFunc(before, func(name, _ string) bool { return strings.HasPrefix(name, filepath.Base(own)) })
	requireMaintenance(t, c, MaintenanceReport{Removed: 1, Unrecorded: len(unrecorded)})
	requireMaintenance(t, c, MaintenanceReport{Unrecorded: len(unrecorded)})
	requireContents(t, c.Root, before)
	requireContents(t, outside, elsewhere)
}

func TestCopiesThatOnlyLookRetiredAreKept(t *testing.T) {
	c := retentionConfig(t)
	for _, retention := range []time.Duration{day, 0} {
		c.Retention = retention
		for _, ending := range []string{"", "-", "-backup", "-almost", "-2026-12-23", "-ABCDEFGHIJKLMNOPQRSTUVWXYZ", "-" + strings.Repeat("0A", 16), strings.Repeat("0a", 16), retiredEnding + "0a", retiredEnding + "-copy", retiredEnding[:31]} {
			control, _ := retainedSession(t, c, "copied")
			copied := filepath.Join(c.Root, expiredPrefix+filepath.Base(control)+ending)
			if err := os.Rename(control, copied); err != nil {
				t.Fatal(err)
			}
			leaveUnused(t, copied, 3650*day)
			before := contents(t, c.Root)
			requireMaintenance(t, c, MaintenanceReport{})
			requireContents(t, c.Root, before)
			if t.Failed() {
				t.Fatalf("maintenance removed a directory that ends with %q", ending)
			}
			if err := os.RemoveAll(copied); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestEverySessionKeepsTheRetentionOfItsNode(t *testing.T) {
	base := configForTest(t)
	node := func(core, name string, retention time.Duration) Config {
		c := base
		c.Namespace, c.DataDir, c.Retention = core, "/state/"+name, retention
		return c
	}
	forever, brief := node("https://core.example", "forever", 0), node("https://other.example", "brief", day)
	usual := node("https://core.example", "usual", 30*day)
	unnamed := usual
	unnamed.DataDir, unnamed.Namespace = "", "https://third.example"
	kept, _ := retainedSession(t, forever, "conversation of the first Agent")
	short, _ := retainedSession(t, brief, "conversation of the first Agent")
	long, _ := retainedSession(t, usual, "conversation of the second Agent")
	anonymous, _ := retainedSession(t, unnamed, "conversation of the second Agent")
	all := []string{kept, short, long, anonymous}
	for _, control := range all {
		leaveUnused(t, control, 2*day)
	}
	requireMaintenance(t, forever, MaintenanceReport{})
	requireMaintenance(t, usual, MaintenanceReport{Removed: 1})
	if exists(short) || !exists(kept) || !exists(long) || !exists(anonymous) {
		t.Fatal("a Node applied its own retention to the session of another Node")
	}
	for _, control := range []string{kept, long, anonymous} {
		leaveUnused(t, control, 31*day)
	}
	unnamed.Retention = day
	requireMaintenance(t, forever, MaintenanceReport{})
	requireMaintenance(t, unnamed, MaintenanceReport{Removed: 2})
	leaveUnused(t, kept, 3650*day)
	requireMaintenance(t, brief, MaintenanceReport{})
	if !exists(kept) {
		t.Fatal("another Node removed a session that must be kept")
	}
}

func TestAChangedRetentionAppliesToTheSessionsOfThatNode(t *testing.T) {
	c := retentionConfig(t)
	c.Retention = 7 * day
	other := c
	other.DataDir, other.Retention = "/state/second", day
	control, memory := retainedSession(t, c, "changed")
	for _, step := range []struct {
		by        *Config
		retention time.Duration
		unused    time.Duration
		removed   int
	}{
		{by: &other, retention: day, unused: 6 * day},
		{by: &c, retention: 90 * day, unused: 6 * day},
		{by: &other, retention: day, unused: 60 * day},
		{by: &c, retention: 90 * day, unused: 60 * day},
		{by: &c, retention: 0, unused: 60 * day},
		{by: &other, retention: day, unused: 3650 * day},
		{by: &c, retention: day, unused: 3650 * day},
		{by: &c, retention: day, unused: 2 * day, removed: 1},
	} {
		if !exists(memory) {
			t.Fatalf("the session was removed before %+v", step)
		}
		leaveUnused(t, control, step.unused)
		step.by.Retention = step.retention
		requireMaintenance(t, *step.by, MaintenanceReport{Removed: step.removed})
	}
	if exists(control) {
		t.Fatal("the shorter retention was never applied")
	}
}

func TestASessionThatAnotherNodeTookOverKeepsItsNewRetention(t *testing.T) {
	first := retentionConfig(t)
	control, memory := retainedSession(t, first, "taken over")
	second := first
	second.DataDir, second.Retention = "/state/second", 0
	retainedSession(t, second, "taken over")
	before := contents(t, control)
	first.Retention = day
	if err := changeRetention(control, first); err != nil {
		t.Fatal(err)
	}
	requireContents(t, control, before)
	leaveUnused(t, control, 3650*day)
	requireMaintenance(t, first, MaintenanceReport{})
	if !exists(memory) {
		t.Fatal("a Node removed a session that another Node had taken over and keeps forever")
	}
	if err := errors.Join(os.Remove(filepath.Join(control, recordName)), changeRetention(control, first)); err != nil || exists(filepath.Join(control, recordName)) {
		t.Fatalf("a session without a record was given one: %v", err)
	}
}

func recordOf(fields ...string) string {
	return "{\n  " + strings.Join(fields, ",\n  ") + "\n}\n"
}

func TestSessionsWithoutAUsableRecordAreKept(t *testing.T) {
	format, otherFormat := `"format": "openlinker.agent-node.session.v1"`, `"format": "another.tool.v1"`
	owner := `"owner": "f0d7a8db71b2c9ae15f5aed873e96f8ff8c53cfd1c0529b22d5fe4b6c6aca565"`
	otherOwner := `"owner": "6b06bcbad4f4956cd7ebce75b418d355f095e8b60ad081716705ee0ff32c6b83"`
	unused, day, never := `"remove_after_unused_seconds": 2592000`, `"remove_after_unused_seconds": 86400`, `"remove_after_unused_seconds": 0`
	valid := recordOf(format, owner, unused)
	elsewhere := filepath.Join(t.TempDir(), "record")
	if err := os.WriteFile(elsewhere, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	damages := map[string]func(string) error{
		"missing":   func(string) error { return nil },
		"link":      func(record string) error { return os.Symlink(elsewhere, record) },
		"directory": func(record string) error { return os.Mkdir(record, 0o700) },
	}
	for name, content := range map[string]string{
		"empty":                       "",
		"not JSON":                    "30 days",
		"null":                        "null",
		"too large":                   valid + strings.Repeat(" ", maxRecordBytes),
		"of another kind":             recordOf(otherFormat, owner, unused),
		"of a newer format":           recordOf(`"archived": true`, format, owner, unused),
		"with a negative time":        recordOf(format, owner, `"remove_after_unused_seconds": -2592000`),
		"without a format":            recordOf(owner, unused),
		"without an owner":            recordOf(format, unused),
		"with a path as the owner":    recordOf(format, `"owner": "/state/first"`, unused),
		"with a cut off owner":        recordOf(format, otherOwner[:len(otherOwner)-3]+`"`, unused),
		"with an owner in capitals":   recordOf(format, `"owner": `+strings.ToUpper(strings.TrimPrefix(otherOwner, `"owner": `)), unused),
		"without a time":              recordOf(format, owner),
		"with a null format":          recordOf(`"format": null`, owner, unused),
		"with a null owner":           recordOf(format, `"owner": null`, unused),
		"with a null time":            recordOf(format, owner, `"remove_after_unused_seconds": null`),
		"never, then a time":          recordOf(format, otherOwner, never, day),
		"a time, then never":          recordOf(format, otherOwner, day, never),
		"the same time twice":         recordOf(format, otherOwner, day, day),
		"a time, then null":           recordOf(format, otherOwner, day, `"remove_after_unused_seconds": null`),
		"another Node, then this one": recordOf(format, otherOwner, owner, day),
		"this Node, then another one": recordOf(format, owner, otherOwner, day),
		"another kind, then ours":     recordOf(otherFormat, format, otherOwner, day),
		"our kind, then another one":  recordOf(format, otherFormat, otherOwner, day),
		"never, then TIME":            recordOf(format, otherOwner, never, strings.ToUpper(day)),
		"NEVER, then a time":          recordOf(format, otherOwner, strings.ToUpper(never), day),
		"with only a TIME":            recordOf(format, otherOwner, strings.ToUpper(day)),
		"in another order":            recordOf(otherOwner, format, day),
		"in another layout":           strings.Join(strings.Fields(recordOf(format, otherOwner, day)), ""),
		"followed by another one":     recordOf(format, otherOwner, day) + recordOf(format, otherOwner, never),
	} {
		damages[name] = func(record string) error { return os.WriteFile(record, []byte(content), 0o600) }
	}
	for name, damage := range damages {
		t.Run(name, func(t *testing.T) {
			c := retentionConfig(t)
			control, memory := retainedSession(t, c, "kept")
			record := filepath.Join(control, recordName)
			if written, err := os.ReadFile(record); err != nil || string(written) != valid {
				t.Fatalf("the Node wrote %q, want %q, error %v", written, valid, err)
			}
			if err := errors.Join(os.Remove(record), damage(record)); err != nil {
				t.Fatal(err)
			}
			requireKept := func(directory string) {
				t.Helper()
				leaveUnused(t, directory, 3650*24*time.Hour)
				before := contents(t, c.Root)
				report, err := Maintain(context.Background(), c)
				if err != nil || report != (MaintenanceReport{Unrecorded: 1}) {
					t.Errorf("maintenance of %s = %+v %v", filepath.Base(directory), report, err)
				}
				requireContents(t, c.Root, before)
			}
			requireKept(control)
			retired := filepath.Join(c.Root, expiredPrefix+filepath.Base(control)+retiredEnding)
			if err := os.Rename(control, retired); err != nil {
				t.Fatal(err)
			}
			requireKept(retired)
			if err := os.Rename(retired, control); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Lstat(record); err == nil && !info.Mode().IsRegular() {
				before := contents(t, c.Root)
				if session, err := OpenClient(t.Context(), c, "kept"); err == nil {
					t.Errorf("a session whose record is not a file was used: %v", session.Close())
				}
				requireContents(t, c.Root, before)
				return
			}
			if control, _ = retainedSession(t, c, "kept"); !exists(memory) {
				t.Fatal("the session was not continued")
			}
			leaveUnused(t, control, 29*24*time.Hour)
			requireMaintenance(t, c, MaintenanceReport{})
			leaveUnused(t, control, 31*24*time.Hour)
			requireMaintenance(t, c, MaintenanceReport{Removed: 1})
		})
	}
}

func TestANodeKnowsItsOwnSessionsWhateverItsDirectoryIsCalled(t *testing.T) {
	directories := []string{
		"/state/first", "/state/with spaces and ünïcödé", "/state/<a> & \"b\" \\ \u2028\x7f\t",
		"/state/\xff", "/state/\xfe", "/state/\xff\xfe", "/state/\ufffd",
		strings.Repeat("/"+strings.Repeat("<&>\u2028\"", 28), 20),
	}
	for index, directory := range directories {
		t.Run(strconv.Itoa(index), func(t *testing.T) {
			c := retentionConfig(t)
			c.DataDir, c.Retention = directory, 0
			control, memory := retainedSession(t, c, "kept")
			for round := range 2 {
				for other := range directories {
					if other != index {
						second := c
						second.DataDir, second.Retention = directories[other], day
						leaveUnused(t, control, 3650*day)
						requireMaintenance(t, second, MaintenanceReport{})
					}
				}
				if !exists(memory) {
					t.Fatalf("round %d: another Node removed a session that must be kept", round)
				}
			}
			for _, step := range []struct {
				retention, unused time.Duration
				removed           int
			}{
				{retention: 90 * day, unused: 3650 * day}, {retention: 90 * day, unused: 60 * day}, {retention: 365 * day, unused: 100 * day},
				{retention: 365 * day, unused: 300 * day}, {retention: day, unused: 300 * day}, {retention: day, unused: 2 * day, removed: 1},
			} {
				if !exists(memory) {
					t.Fatalf("the session was removed before %+v", step)
				}
				leaveUnused(t, control, step.unused)
				c.Retention = step.retention
				requireMaintenance(t, c, MaintenanceReport{Removed: step.removed})
			}
			if exists(control) {
				t.Fatal("the shorter retention was never applied")
			}
		})
	}
}

func TestUseByAnEarlierVersionCounts(t *testing.T) {
	c := retentionConfig(t)
	control, memory := retainedSession(t, c, "used-after-a-downgrade")
	leaveUnused(t, control, 31*day)
	policy, err := os.CreateTemp(control, "policy-*.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(policy.Close(), os.Remove(policy.Name())); err != nil {
		t.Fatal(err)
	}
	requireMaintenance(t, c, MaintenanceReport{})
	if !exists(memory) {
		t.Fatal("a session in regular use was removed")
	}
}

func TestMaintenanceNeverTouchesASessionInUse(t *testing.T) {
	c := retentionConfig(t)
	session, err := OpenClient(context.Background(), c, "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	leaveUnused(t, session.control, 365*day)
	requireMaintenance(t, c, MaintenanceReport{})
	c.Retention = day
	requireMaintenance(t, c, MaintenanceReport{})
	if !exists(session.Workspace()) {
		t.Fatal("removed a session in use")
	}
}

func TestSessionUseIsRecordedOnOpenAndClose(t *testing.T) {
	c := retentionConfig(t)
	control, _ := retainedSession(t, c, "used")
	leaveUnused(t, control, 40*day)
	session, err := OpenClient(context.Background(), c, "used")
	if err != nil {
		t.Fatal(err)
	}
	requireRecentUse(t, control)
	record := filepath.Join(control, recordName)
	written, err := os.Stat(record)
	if err != nil {
		t.Fatal(err)
	}
	leaveUnused(t, control, 40*day)
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	requireRecentUse(t, control)
	if after, err := os.Stat(record); err != nil || !os.SameFile(written, after) || !after.ModTime().Equal(written.ModTime()) {
		t.Fatalf("closing a session needs disk space for an unchanged record: %v", err)
	}
}

func TestMaintenanceRemovesStubbornContentWithoutLeavingTheSession(t *testing.T) {
	c := retentionConfig(t)
	control, memory := retainedSession(t, c, "stubborn")
	workspace := filepath.Dir(memory)
	outside := t.TempDir()
	precious := filepath.Join(outside, "precious")
	if err := os.WriteFile(precious, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(workspace, "locked", "deeper")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(
		os.Symlink(outside, filepath.Join(workspace, "escape")),
		os.Symlink(precious, filepath.Join(locked, "escape-file")),
		os.WriteFile(filepath.Join(locked, "file"), []byte("x"), 0o400),
	); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		for _, command := range [][]string{
			{"/usr/bin/chflags", "uchg", filepath.Join(locked, "file")},
			{"/usr/bin/chflags", "-h", "uchg", filepath.Join(workspace, "escape")},
			{"/bin/chmod", "+a", "everyone deny delete,delete_child,add_file", locked},
			{"/usr/bin/chflags", "uappnd", locked},
		} {
			if output, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v %s", command, err, output)
			}
		}
	}
	if err := os.Chmod(filepath.Dir(locked), 0o000); err != nil {
		t.Fatal(err)
	}
	leaveUnused(t, control, 31*day)
	requireMaintenance(t, c, MaintenanceReport{Removed: 1})
	if exists(control) {
		t.Fatal("stubborn session survived")
	}
	if entries, err := os.ReadDir(c.Root); err != nil || len(entries) != 0 {
		t.Fatalf("partial session left behind: %v %v", entries, err)
	}
	raw, err := os.ReadFile(precious)
	info, statErr := os.Stat(outside)
	if err != nil || string(raw) != "keep" || statErr != nil || info.Mode().Perm() == 0 {
		t.Fatalf("maintenance followed a link out of the session: %q %v %v", raw, err, statErr)
	}
}

func TestMaintenanceFinishesAnInterruptedRemoval(t *testing.T) {
	c := retentionConfig(t)
	for _, retention := range []time.Duration{30 * day, 0} {
		c.Retention = retention
		control, memory := retainedSession(t, c, "interrupted")
		retired := retireSession(t, control)
		relative, err := filepath.Rel(control, memory)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(retired, relative)); err != nil {
			t.Fatal(err)
		}
		session, err := OpenClient(context.Background(), c, "interrupted")
		if err != nil {
			t.Fatal(err)
		}
		if exists(filepath.Join(session.Workspace(), "memory")) {
			t.Fatal("a half-removed session was reused")
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		requireMaintenance(t, c, MaintenanceReport{})
		if exists(retired) || !exists(control) {
			t.Fatal("the interrupted removal was not finished")
		}
	}
}

func TestAFailedRemovalIsTriedAgain(t *testing.T) {
	inUse := errors.New("still in use")
	for name, attempt := range map[string]func(top *os.Root, remove func() error) error{
		"nothing was removed": func(*os.Root, func() error) error { return inUse },
		"a file came back": func(top *os.Root, remove func() error) error {
			return errors.Join(remove(), top.WriteFile("again", nil, 0o600), inUse)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := retentionConfig(t)
			control, _ := retainedSession(t, c, "unremovable")
			leaveUnused(t, control, 31*day)
			previous := emptyDirectory
			defer func() { emptyDirectory = previous }()
			emptyDirectory = func(top *os.Root, kept string) error {
				return attempt(top, func() error { return previous(top, kept) })
			}
			report, err := Maintain(context.Background(), c)
			if err == nil || report.Removed != 1 || exists(control) {
				t.Fatalf("an incomplete removal was not reported: %+v %v", report, err)
			}
			emptyDirectory = previous
			requireMaintenance(t, c, MaintenanceReport{})
			if entries, err := os.ReadDir(c.Root); err != nil || len(entries) != 0 {
				t.Fatalf("the removal was not finished later: %v %v", entries, err)
			}
		})
	}
}

func TestMaintenanceCanBeDisabledOrFindNothing(t *testing.T) {
	c := retentionConfig(t)
	requireMaintenance(t, c, MaintenanceReport{})
	if exists(c.Root) {
		t.Fatal("maintenance without sessions changed state")
	}
	control, _ := retainedSession(t, c, "kept")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	leaveUnused(t, control, 3650*day)
	if _, err := Maintain(canceled, c); !errors.Is(err, context.Canceled) || !exists(control) {
		t.Fatalf("canceled maintenance still removed data: %v", err)
	}
	c.Retention = 0
	requireMaintenance(t, c, MaintenanceReport{})
	if !exists(control) {
		t.Fatal("disabled retention removed a session")
	}
}

func TestMaintenanceStopsLeftoversBeforeRemoving(t *testing.T) {
	c := retentionConfig(t)
	control, _ := retainedSession(t, c, "leftover")
	leaveUnused(t, control, 31*day)
	previous := terminateSandboxed
	defer func() { terminateSandboxed = previous }()
	terminateSandboxed = func(context.Context, providerprocess.SandboxScope) (int, error) {
		return 0, providerprocess.ErrSandboxCleanup
	}
	if report, err := Maintain(context.Background(), c); !errors.Is(err, providerprocess.ErrSandboxCleanup) || report.Removed != 0 || !exists(control) {
		t.Fatalf("removed a session that still has processes: %+v %v", report, err)
	}
	stopped := 0
	terminateSandboxed = func(_ context.Context, scope providerprocess.SandboxScope) (int, error) {
		if scope.Writable != filepath.Join(control, "data", "workspace") || !exists(scope.Writable) || !exists(scope.Hidden) {
			t.Errorf("processes were checked against missing paths: %+v", scope)
		}
		stopped++
		return 0, nil
	}
	if report, err := Maintain(context.Background(), c); err != nil || report.Removed != 1 || stopped != 1 {
		t.Fatalf("leftover check was skipped: %+v %v %d", report, err, stopped)
	}
}

func TestOpeningASessionDuringMaintenanceNeverUsesARemovedDirectory(t *testing.T) {
	c := retentionConfig(t)
	other := c
	other.DataDir, other.Retention = "/state/second", day
	future := func() time.Time { return time.Now().Add(60 * day) }
	stop := make(chan struct{})
	var group sync.WaitGroup
	for _, config := range []Config{c, other} {
		group.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					if _, err := maintain(context.Background(), config, future()); err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
	}
	for round := range 40 {
		session, err := OpenClient(context.Background(), c, "contended")
		if err != nil {
			t.Errorf("round %d could not open the session: %v", round, err)
			break
		}
		memory := filepath.Join(session.Workspace(), "memory")
		if err := os.WriteFile(memory, []byte("mine"), 0o600); err != nil {
			t.Errorf("round %d uses a removed directory: %v", round, err)
		}
		time.Sleep(time.Millisecond)
		if raw, err := os.ReadFile(memory); err != nil || string(raw) != "mine" {
			t.Errorf("round %d lost its files while in use: %v", round, err)
		}
		if err := session.Close(); err != nil {
			t.Errorf("round %d close: %v", round, err)
		}
	}
	close(stop)
	group.Wait()
}

func TestNodesCleaningAtTheSameTimeRemoveEachSessionOnce(t *testing.T) {
	first := retentionConfig(t)
	second := first
	second.DataDir, second.Retention = "/state/second", day
	keeper := first
	keeper.DataDir, keeper.Retention = "/state/keeper", 0
	kept, _ := retainedSession(t, keeper, "kept")
	leaveUnused(t, kept, 3650*day)
	const each = 8
	for index := range each {
		for _, c := range []Config{first, second} {
			control, _ := retainedSession(t, c, c.DataDir+strconv.Itoa(index))
			leaveUnused(t, control, 40*day)
		}
	}
	var removed atomic.Int64
	var group sync.WaitGroup
	for _, c := range []Config{first, second, first, second} {
		group.Go(func() {
			report, err := Maintain(context.Background(), c)
			if err != nil {
				t.Error(err)
			}
			removed.Add(int64(report.Removed))
		})
	}
	group.Wait()
	requireMaintenance(t, first, MaintenanceReport{})
	if entries, err := os.ReadDir(first.Root); removed.Load() != 2*each || err != nil || len(entries) != 1 || !exists(kept) {
		t.Fatalf("removed %d of %d sessions, left %v: %v", removed.Load(), 2*each, entries, err)
	}
}

func TestDiscardRemovesTheWholeSession(t *testing.T) {
	c := retentionConfig(t)
	session, err := OpenClient(context.Background(), c, "disposable")
	if err != nil {
		t.Fatal(err)
	}
	temp := session.temporary.path
	if err := session.Discard(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(c.Root); err != nil || len(entries) != 0 || exists(temp) {
		t.Fatalf("disposable session left data: %v %v", entries, err)
	}
	if err := session.Discard(); err != nil {
		t.Fatalf("second discard: %v", err)
	}
}

func TestCloseOutlastsAProcessThatIsStillEnding(t *testing.T) {
	session, err := OpenClient(context.Background(), configForTest(t), "ending-process")
	if err != nil {
		t.Fatal(err)
	}
	busy, stop, ended := filepath.Join(session.Temp(), "busy"), make(chan struct{}), make(chan struct{})
	writing := make(chan struct{})
	go func() {
		defer close(ended)
		for index := 0; ; index++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Mkdir(busy, 0o700)
			_ = os.WriteFile(filepath.Join(busy, strconv.Itoa(index)), nil, 0o600)
			if index == 100 {
				close(writing)
			}
		}
	}()
	<-writing
	time.AfterFunc(300*time.Millisecond, func() { close(stop) })
	err = session.Close()
	<-ended
	if err != nil || exists(session.temporary.path) {
		t.Fatalf("a process that was still ending spoiled the session: %v", err)
	}
}

func TestCloseRemovesStubbornTemporaryFiles(t *testing.T) {
	session, err := OpenClient(context.Background(), configForTest(t), "stubborn-temp")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(session.Temp(), "locked")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(filepath.Join(directory, "file"), nil, 0o600), os.Chmod(directory, 0o500)); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil || exists(session.temporary.path) {
		t.Fatalf("temporary files survived: %v", err)
	}
}
