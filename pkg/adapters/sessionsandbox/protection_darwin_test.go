package sessionsandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	denyEverything = "everyone deny list,search,add_file,add_subdirectory,delete_child,readattr,writeattr,readextattr,writeextattr,readsecurity,writesecurity,chown,delete"
	denyNames      = "everyone deny list,search"
	denyAttributes = "everyone deny readattr"
	denyDeletion   = "everyone deny delete"
)

func protect(t *testing.T, path string, commands ...[]string) {
	t.Helper()
	t.Cleanup(func() {
		for _, command := range [][]string{{"/bin/chmod", "-N"}, {"/usr/bin/chflags", "nouchg"}, {"/bin/chmod", "-N"}, {"/bin/chmod", "700"}} {
			_ = exec.Command(command[0], append(command[1:], path)...).Run()
		}
	})
	for _, command := range commands {
		if output, err := exec.Command(command[0], append(command[1:], path)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
}

func deny(rights string) []string { return []string{"/bin/chmod", "+a", rights} }

var immutable = []string{"/usr/bin/chflags", "uchg"}

func resolvedDirectory(t *testing.T) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func protection(t *testing.T, path string) string {
	t.Helper()
	output, err := exec.Command("/bin/ls", "-ldeO", path).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	return string(output)
}

func TestProtectedDirectoriesAndFilesAreCounted(t *testing.T) {
	unreadable := []string{"/bin/chmod", "000"}
	for name, commands := range map[string][][]string{
		"no names":                         {deny(denyNames)},
		"no attributes":                    {deny(denyAttributes)},
		"nothing at all":                   {deny(denyEverything)},
		"an immutable locked directory":    {unreadable, immutable},
		"locked and closed at the same":    {unreadable, deny(denyEverything)},
		"no names for everything below it": {deny(denyNames + ",file_inherit,directory_inherit")},
	} {
		kinds := []string{"itself", "outer", "inner"}
		if !strings.Contains(commands[0][len(commands[0])-1], "inherit") {
			kinds = append(kinds, "file")
		}
		for _, kind := range kinds {
			t.Run(name+" "+kind, func(t *testing.T) {
				root := filepath.Join(resolvedDirectory(t), "session")
				paths := map[string]string{"itself": root, "outer": filepath.Join(root, "outer"), "inner": filepath.Join(root, "outer", "inner"), "file": filepath.Join(root, "outer", "inner", "large")}
				if err := os.MkdirAll(paths["inner"], 0o700); err != nil {
					t.Fatal(err)
				}
				writeBytes(t, paths["file"], 3*megabyte)
				writeBytes(t, filepath.Join(paths["outer"], "small"), megabyte)
				protect(t, paths[kind], commands...)
				for range 2 {
					usage, err := measureDirectories(context.Background(), 2*megabyte, root)
					if err != nil {
						t.Fatal(err)
					}
					if usage.total < 4*megabyte || usage.total > 5*megabyte || len(usage.large) != 1 {
						t.Fatalf("protected files were measured wrongly: %+v", usage)
					}
				}
			})
		}
	}
}

func TestSeveralProtectedDirectoriesInsideEachOtherAreCounted(t *testing.T) {
	root := resolvedDirectory(t)
	path, all := root, []string{root}
	for range 5 {
		path = filepath.Join(path, "closed")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		all = append(all, path)
	}
	writeBytes(t, filepath.Join(path, "large"), 3*megabyte)
	for index := len(all) - 1; index >= 0; index-- {
		protect(t, all[index], []string{"/bin/chmod", "000"}, deny(denyEverything))
	}
	usage, err := measureDirectories(context.Background(), 2*megabyte, root)
	if err != nil || usage.total < 3*megabyte || len(usage.large) != 1 {
		t.Fatalf("files behind several protected directories were measured wrongly: %+v %v", usage, err)
	}
}

func TestProtectionThatHidesNothingIsKept(t *testing.T) {
	root := t.TempDir()
	directory, file := filepath.Join(root, "directory"), filepath.Join(root, "file")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	writeBytes(t, file, 1)
	for _, path := range []string{directory, file} {
		protect(t, path, deny(denyDeletion), immutable)
	}
	before := protection(t, directory) + protection(t, file)
	if !strings.Contains(before, "uchg") || !strings.Contains(before, "deny delete") {
		t.Fatalf("the entries are not protected: %s", before)
	}
	if _, err := measureDirectories(context.Background(), megabyte, root); err != nil {
		t.Fatal(err)
	}
	if after := protection(t, directory) + protection(t, file); after != before {
		t.Fatalf("measuring changed protection that hides nothing:\n%s\n%s", before, after)
	}
}

func TestProtectionOutsideTheSessionSurvivesTheMeasurement(t *testing.T) {
	outside, session := filepath.Join(resolvedDirectory(t), "outside"), resolvedDirectory(t)
	inner := filepath.Join(outside, "inner")
	if err := errors.Join(os.MkdirAll(inner, 0o700), os.Symlink(outside, filepath.Join(session, "link")), os.Symlink(inner, filepath.Join(session, "inner"))); err != nil {
		t.Fatal(err)
	}
	protect(t, inner, deny(denyNames))
	protect(t, outside, deny(denyNames))
	if _, err := measureDirectories(context.Background(), megabyte, session); err != nil {
		t.Fatal(err)
	}
	if _, err := measureDirectories(context.Background(), megabyte, filepath.Join(session, "link")); err == nil {
		t.Error("a link was measured as the session")
	}
	if _, err := os.ReadDir(outside); err == nil {
		t.Error("a directory outside of the session lost its protection")
	}
	if !strings.Contains(protection(t, outside), "deny list,search") {
		t.Error("the access list of a directory outside of the session was changed")
	}
}

func TestAProtectedSessionStopsNoOrderAndHidesNoFile(t *testing.T) {
	session := limitedSession(t, Limits{MaxDiskBytes: 4 * megabyte})
	guard := session.newGuard()
	guard.timing.disk = time.Millisecond
	ctx, err := guard.start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Stop()
	hidden := filepath.Join(session.Workspace(), "hidden")
	if err := os.Mkdir(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	growing, err := os.OpenFile(filepath.Join(hidden, "growing"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer growing.Close()
	close := func(directories ...string) {
		for _, directory := range directories {
			command := deny(denyEverything)
			_ = exec.Command(command[0], append(command[1:], directory)...).Run()
		}
	}
	directories := []string{hidden, session.Workspace(), session.Temp(), session.ToolHome()}
	for _, directory := range directories {
		protect(t, directory)
	}
	for range 20 {
		close(directories...)
		time.Sleep(20 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatalf("protected directories stopped the order: %v", context.Cause(ctx))
	}
	if _, err := growing.Write(make([]byte, 6*megabyte)); err != nil {
		t.Fatal(err)
	}
	close(directories...)
	awaitLimit(t, ctx, ResourceDisk)
}

func TestTheNextOrderWorksWhateverACommandProtected(t *testing.T) {
	for name, commands := range map[string][][]string{
		"no names":                      {deny(denyNames)},
		"no attributes":                 {deny(denyAttributes)},
		"no new files":                  {deny("everyone deny add_file,add_subdirectory")},
		"nothing at all":                {deny(denyEverything)},
		"immutable":                     {immutable},
		"locked and immutable":          {{"/bin/chmod", "000"}, immutable},
		"locked and closed at the same": {{"/bin/chmod", "000"}, deny(denyEverything)},
	} {
		t.Run(name, func(t *testing.T) {
			c := configForTest(t)
			c.Limits = Limits{MaxDiskBytes: megabyte}
			for order := range 3 {
				session, err := OpenClient(t.Context(), c, "protection")
				if err != nil {
					t.Fatalf("order %d was refused: %v", order+1, err)
				}
				_, guard, err := session.Guard(t.Context())
				if err != nil {
					t.Fatalf("order %d was refused: %v", order+1, err)
				}
				guard.Stop()
				for _, directory := range []string{session.Workspace(), session.ToolHome()} {
					requirePermissions(t, directory, 0o700)
					note := filepath.Join(directory, "note")
					if raw, err := os.ReadFile(note); order > 0 && (err != nil || string(raw) != "kept") {
						t.Fatalf("the files of the conversation are gone: %q %v", raw, err)
					}
					if err := errors.Join(os.WriteFile(note, []byte("kept"), 0o600), os.WriteFile(note+strconv.Itoa(order), nil, 0o600)); err != nil {
						t.Fatalf("order %d cannot work in its directory: %v", order+1, err)
					}
				}
				for _, directory := range []string{session.Workspace(), session.ToolHome(), session.Temp()} {
					protect(t, directory, commands...)
				}
				if err := session.Close(); err != nil || exists(session.temporary.path) {
					t.Fatalf("order %d did not end cleanly: %v", order+1, err)
				}
			}
		})
	}
}

func TestAProtectedEntryOfNodeIsRemoved(t *testing.T) {
	for name, commands := range map[string][][]string{
		"nothing at all":                {deny(denyEverything)},
		"immutable":                     {immutable},
		"locked and immutable":          {{"/bin/chmod", "000"}, immutable},
		"locked and closed at the same": {{"/bin/chmod", "000"}, deny(denyEverything)},
	} {
		t.Run(name, func(t *testing.T) {
			session := limitedSession(t, Limits{})
			entry := filepath.Join(session.Workspace(), ".openlinker-inputs")
			inner := filepath.Join(entry, "inner")
			file := filepath.Join(inner, "file")
			if err := errors.Join(os.MkdirAll(inner, 0o700), os.WriteFile(file, nil, 0o600)); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{file, inner, entry, session.Workspace()} {
				protect(t, path, commands...)
			}
			if err := session.RemoveFromWorkspace(".openlinker-inputs"); err != nil {
				t.Fatal(err)
			}
			requireEntries(t, session.Workspace())
		})
	}
}

func denyNewFiles(t *testing.T, directory string) {
	t.Helper()
	protect(t, directory, deny("everyone deny read,readattr,file_inherit,directory_inherit,only_inherit"))
}
