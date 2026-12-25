package sessionsandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFlagsAndAccessListsDoNotPreventRemoval(t *testing.T) {
	deny := func(rights string) []string { return []string{"/bin/chmod", "+a", "everyone deny " + rights} }
	for name, commands := range map[string][][]string{
		"no removal of itself":     {deny("delete")},
		"no removal of its files":  {deny("delete_child,add_file,add_subdirectory")},
		"no names":                 {deny("list,search,readattr,readextattr,readsecurity")},
		"no changes":               {deny("write,append,writeattr,writeextattr,writesecurity,chown")},
		"immutable":                {{"/usr/bin/chflags", "uchg"}},
		"append only":              {{"/usr/bin/chflags", "uappnd"}},
		"everything at the same":   {deny("list,search,delete,delete_child,writeattr,writesecurity"), {"/bin/chmod", "0000"}, {"/usr/bin/chflags", "uchg,uappnd"}},
		"an entry for the parents": {deny("delete,file_inherit,directory_inherit")},
	} {
		for _, kind := range []string{"itself", "directory", "file"} {
			t.Run(name+" "+kind, func(t *testing.T) {
				top := filepath.Join(t.TempDir(), "top")
				directory := filepath.Join(top, "directory")
				target := filepath.Join(top, strings.TrimPrefix(kind, "itself"))
				if err := errors.Join(
					os.MkdirAll(filepath.Join(directory, "inner"), 0o700),
					os.WriteFile(filepath.Join(directory, "inner", "file"), nil, 0o600),
					os.WriteFile(filepath.Join(top, "file"), nil, 0o600),
				); err != nil {
					t.Fatal(err)
				}
				for _, command := range commands {
					if output, err := exec.Command(command[0], append(command[1:], target)...).CombinedOutput(); err != nil {
						t.Skipf("%v does not apply to a %s: %s", command, kind, output)
					}
				}
				if err := os.RemoveAll(top); err == nil && name != "no changes" && name != "an entry for the parents" {
					t.Logf("the system removes a %s with %q without help", kind, name)
				}
				if err := removePath(t, top); err != nil || exists(top) {
					t.Fatalf("%s with %q survived: %v", kind, name, err)
				}
			})
		}
	}
}

func TestAccessListsBehindLongPathsDoNotPreventRemoval(t *testing.T) {
	for name, rootName := range map[string]string{"an ordinary place": "top", "a place with a long path": strings.Repeat("r", 250)} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			top := filepath.Join(parent, rootName)
			protected := filepath.Join(parent, "protected")
			if err := errors.Join(os.Mkdir(top, 0o700), os.Mkdir(protected, 0o700), os.WriteFile(filepath.Join(protected, "file"), nil, 0o600)); err != nil {
				t.Fatal(err)
			}
			if output, err := exec.Command("/bin/chmod", "+a", "everyone deny delete", filepath.Join(protected, "file")).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, output)
			}
			nestDirectories(t, top, strings.Repeat("n", 200), 6, func(*os.Root) error { return nil })
			root, err := os.OpenRoot(parent)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			deepest := filepath.Join(rootName, strings.TrimSuffix(strings.Repeat(strings.Repeat("n", 200)+"/", 6), "/"))
			if err := root.Rename("protected", filepath.Join(deepest, "protected")); err != nil {
				t.Fatal(err)
			}
			if err := removePath(t, top); err != nil || exists(top) {
				t.Fatalf("a protected file behind a long path survived: %v", err)
			}
		})
	}
}

func TestProtectedEntriesWithVeryLongNamesAreRemoved(t *testing.T) {
	name := strings.Repeat("中", 255)
	for _, protection := range [][]string{{"/bin/chmod", "+a", "everyone deny delete"}, {"/usr/bin/chflags", "uchg"}} {
		for _, kind := range []string{"file", "directory"} {
			t.Run(protection[len(protection)-1]+" "+kind, func(t *testing.T) {
				top := filepath.Join(t.TempDir(), "top")
				parent := filepath.Join(top, strings.Repeat("a", 200), strings.Repeat("b", 200))
				if err := os.MkdirAll(parent, 0o700); err != nil {
					t.Fatal(err)
				}
				root, err := os.OpenRoot(parent)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				if kind == "file" {
					err = root.WriteFile(name, nil, 0o600)
				} else {
					err = errors.Join(root.Mkdir(name, 0o700), root.WriteFile(filepath.Join(name, "file"), nil, 0o600))
				}
				if err != nil {
					t.Fatal(err)
				}
				protect := exec.Command(protection[0], append(protection[1:], name)...)
				protect.Dir = parent
				if output, err := protect.CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, output)
				}
				if err := removePath(t, top); err != nil || exists(top) {
					t.Fatal("a protected entry with a very long name survived")
				}
			})
		}
	}
}

func TestProtectionOutsideTheDirectoryIsKept(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	top, neighbour := filepath.Join(parent, "top"), filepath.Join(parent, "neighbour")
	protected := filepath.Join(neighbour, "file")
	if err := errors.Join(os.Mkdir(top, 0o700), os.Mkdir(neighbour, 0o700), os.WriteFile(protected, nil, 0o600), os.Symlink(neighbour, filepath.Join(top, "link"))); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{protected, neighbour} {
		for _, command := range [][]string{{"/bin/chmod", "+a", "everyone deny delete"}, {"/usr/bin/chflags", "uchg"}} {
			if output, err := exec.Command(command[0], append(command[1:], path)...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, output)
			}
		}
	}
	opened := func(path string) *os.Root {
		root, err := os.OpenRoot(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return root
	}
	for _, name := range []string{"link", "link/file"} {
		clearProtectionInside(opened(top), name)
	}
	if err := os.WriteFile(filepath.Join(neighbour, "new"), nil, 0o600); err == nil {
		t.Error("a directory outside lost its protection through a link")
	}
	clearProtectionInside(opened(parent), "neighbour")
	if err := os.Remove(protected); err == nil {
		t.Fatal("a file outside the directory lost its protection through a link")
	}
	clearProtectionInside(opened(neighbour), "file")
	if err := os.Remove(protected); err != nil {
		t.Fatalf("a protected file cannot be removed: %v", err)
	}
}
