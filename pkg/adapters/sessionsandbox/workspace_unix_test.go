//go:build darwin || linux

package sessionsandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func TestEveryOrderStartsWithDirectoriesWhoseNewFilesAreUsable(t *testing.T) {
	c := configForTest(t)
	for order := range 3 {
		session, err := OpenClient(t.Context(), c, "inherited")
		if err != nil {
			t.Fatalf("order %d was refused: %v", order+1, err)
		}
		for _, name := range []string{"workspace", "home", "codex", "claude", "tmp"} {
			inner := filepath.Join(session.data, name, "inner"+strconv.Itoa(order))
			file := filepath.Join(inner, "file")
			err := errors.Join(os.Mkdir(inner, 0o700), os.WriteFile(file, []byte("usable"), 0o600))
			raw, readErr := os.ReadFile(file)
			if err := errors.Join(err, readErr); err != nil || string(raw) != "usable" {
				t.Fatalf("order %d cannot use new files in %s: %q %v", order+1, name, raw, err)
			}
			denyNewFiles(t, filepath.Join(session.data, name))
			hidden := filepath.Join(session.data, name, "hidden"+strconv.Itoa(order))
			_ = os.WriteFile(hidden, nil, 0o600)
			if _, err := os.ReadFile(hidden); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("new files are not closed as intended: %v", err)
			}
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAnEntryOfNodeIsRemovedWhateverACommandMadeOfIt(t *testing.T) {
	const name = ".openlinker-inputs"
	for title, change := range map[string]func(workspace, entry, outside string) error{
		"untouched":            func(_, _, _ string) error { return nil },
		"gone":                 func(_, entry, _ string) error { return os.RemoveAll(entry) },
		"locked inside":        func(_, entry, _ string) error { return os.Chmod(filepath.Join(entry, "inner"), 0) },
		"locked":               func(_, entry, _ string) error { return os.Chmod(entry, 0) },
		"in a read-only place": func(workspace, _, _ string) error { return os.Chmod(workspace, 0o500) },
		"in a locked place": func(workspace, entry, _ string) error {
			return errors.Join(os.Chmod(filepath.Join(entry, "inner"), 0), os.Chmod(entry, 0), os.Chmod(workspace, 0))
		},
		"a file": func(_, entry, _ string) error { return errors.Join(os.RemoveAll(entry), os.WriteFile(entry, nil, 0)) },
		"a pipe": func(_, entry, _ string) error { return errors.Join(os.RemoveAll(entry), unix.Mkfifo(entry, 0)) },
		"a link to the outside": func(_, entry, outside string) error {
			return errors.Join(os.RemoveAll(entry), os.Symlink(outside, entry))
		},
		"a link to its neighbor": func(_, entry, _ string) error { return errors.Join(os.RemoveAll(entry), os.Symlink("kept", entry)) },
		"a link inside":          func(_, entry, outside string) error { return os.Symlink(outside, filepath.Join(entry, "link")) },
	} {
		t.Run(title, func(t *testing.T) {
			session, outside := limitedSession(t, Limits{}), t.TempDir()
			workspace, entry := session.Workspace(), filepath.Join(session.Workspace(), name)
			if err := errors.Join(
				os.MkdirAll(filepath.Join(entry, "inner"), 0o700), os.WriteFile(filepath.Join(entry, "inner", "file"), nil, 0o600),
				os.Mkdir(filepath.Join(workspace, "kept"), 0o700), os.WriteFile(filepath.Join(workspace, "kept", "file"), nil, 0o600),
				os.WriteFile(filepath.Join(outside, "file"), nil, 0o600), os.Chmod(outside, 0o755), change(workspace, entry, outside),
			); err != nil {
				t.Fatal(err)
			}
			if err := session.RemoveFromWorkspace(name); err != nil {
				t.Fatal(err)
			}
			requireEntries(t, workspace, "kept")
			requireEntries(t, filepath.Join(workspace, "kept"), "file")
			requireEntries(t, outside, "file")
			requirePermissions(t, outside, 0o755)
		})
	}
}

func TestOnlyADirectoryIsReopenedInTheWorkspace(t *testing.T) {
	const name = ".client"
	for title, test := range map[string]struct {
		prepare func(workspace, entry, outside string) error
		want    os.FileMode
	}{
		"open":     {func(_, entry, _ string) error { return os.Mkdir(entry, 0o755) }, os.ModeDir | 0o700},
		"closed":   {func(_, entry, _ string) error { return errors.Join(os.Mkdir(entry, 0o700), os.Chmod(entry, 0)) }, os.ModeDir | 0o700},
		"missing":  {func(_, _, _ string) error { return nil }, 0},
		"a file":   {func(_, entry, _ string) error { return os.WriteFile(entry, nil, 0o400) }, 0o400},
		"a pipe":   {func(_, entry, _ string) error { return unix.Mkfifo(entry, 0o400) }, os.ModeNamedPipe | 0o400},
		"a link":   {func(_, entry, outside string) error { return os.Symlink(outside, entry) }, os.ModeSymlink},
		"a circle": {func(_, entry, _ string) error { return os.Symlink(name, entry) }, os.ModeSymlink},
	} {
		t.Run(title, func(t *testing.T) {
			session, outside := limitedSession(t, Limits{}), t.TempDir()
			entry := filepath.Join(session.Workspace(), name)
			if err := errors.Join(os.Chmod(outside, 0o755), test.prepare(session.Workspace(), entry, outside)); err != nil {
				t.Fatal(err)
			}
			session.ReopenInWorkspace(name)
			info, err := os.Lstat(entry)
			if test.want == 0 {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("an entry was created: %v %v", info, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			found := info.Mode()
			if test.want == os.ModeSymlink {
				found = found.Type()
			}
			if found != test.want {
				t.Errorf("the entry is %v instead of %v", found, test.want)
			}
			requirePermissions(t, outside, 0o755)
		})
	}
}

func TestADeepEntryOfNodeLeavesNothingInTheWorkspace(t *testing.T) {
	session := limitedSession(t, Limits{})
	entry := filepath.Join(session.Workspace(), ".openlinker-inputs")
	if err := errors.Join(os.Mkdir(entry, 0o700), os.WriteFile(filepath.Join(session.Workspace(), "kept"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	stackDirectories(t, entry, 5)
	if err := session.RemoveFromWorkspace(".openlinker-inputs"); err != nil {
		t.Fatal(err)
	}
	requireEntries(t, session.Workspace(), "kept")
}

func TestNothingIsRemovedThroughAReplacedWorkspace(t *testing.T) {
	const name = ".openlinker-inputs"
	for title, link := range map[string]string{"outside of the session": t.TempDir(), "inside of the session": "home"} {
		t.Run(title, func(t *testing.T) {
			session := limitedSession(t, Limits{})
			workspace, target := session.Workspace(), link
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(workspace), link)
			}
			if err := errors.Join(os.Mkdir(filepath.Join(target, name), 0o700), os.WriteFile(filepath.Join(target, name, "file"), nil, 0o600), os.Chmod(target, 0o755),
				os.Remove(workspace), os.Symlink(link, workspace)); err != nil {
				t.Fatal(err)
			}
			if err := session.RemoveFromWorkspace(name); err == nil {
				t.Error("a link was accepted as the workspace")
			}
			if _, err := session.OpenWorkspace(); err == nil || err.Error() != "cannot open the workspace of a session" {
				t.Errorf("opening a link as the workspace ended with %v", err)
			}
			requireEntries(t, filepath.Join(target, name), "file")
			requirePermissions(t, target, 0o755)
		})
	}
}

func requireEntries(t *testing.T, directory string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	found := make([]string, 0, len(entries))
	for _, entry := range entries {
		found = append(found, entry.Name())
	}
	if !slices.Equal(found, want) {
		t.Fatalf("%s holds %q instead of %q", filepath.Base(directory), found, want)
	}
}
