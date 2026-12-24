//go:build darwin || linux

package skillpackages

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func recordEvents(request *Request) *[]string {
	events := &[]string{}
	request.Emit = func(kind string, _ any) error {
		*events = append(*events, kind)
		return nil
	}
	return events
}

func requireInstructions(t *testing.T, result Result) {
	t.Helper()
	if len(result.Packages) != 1 {
		t.Fatalf("loaded %d packages", len(result.Packages))
	}
	for name, want := range map[string]string{"SKILL.md": "ORIGINAL-INSTRUCTION", "refs/input.txt": "original data", "refs/empty.txt": ""} {
		if raw, err := os.ReadFile(filepath.Join(result.Packages[0].Directory, name)); err != nil || string(raw) != want {
			t.Fatalf("%s holds %q: %v", name, raw, err)
		}
	}
}

func gitThatLeaves(t *testing.T, marker string) {
	t.Helper()
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "git"), []byte("#!/bin/sh\n: > '"+marker+"'\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestARepositoryInAWorkspaceOfCommandsIsLeftAlone(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "git-was-started")
	gitThatLeaves(t, marker)
	for name, prepare := range map[string]func(workspace string) error{
		"an ordinary one": func(workspace string) error { return os.Mkdir(filepath.Join(workspace, ".git"), 0o700) },
		"a link to a repository": func(workspace string) error {
			return os.WriteFile(filepath.Join(workspace, ".git"), []byte("gitdir: nested/.git\n"), 0o600)
		},
		"a locked one": func(workspace string) error {
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(workspace, ".git"), 0o700) })
			return os.Mkdir(filepath.Join(workspace, ".git"), 0)
		},
		"an endless pipe": func(workspace string) error { return syscall.Mkfifo(filepath.Join(workspace, ".git"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			if err := prepare(workspace); err != nil {
				t.Fatal(err)
			}
			result, err := Load(t.Context(), isolatedRequest(t, nil), "codex", workspace, Cache{})
			if err != nil {
				t.Fatal(err)
			}
			requireInstructions(t, result)
			if _, err := os.Lstat(marker); err == nil {
				t.Fatal("git was started in a workspace of commands")
			}
			if raw, err := os.ReadFile(filepath.Join(workspace, DirectoryName, ".gitignore")); err != nil || !slices.Contains(strings.Split(string(raw), "\n"), "*") {
				t.Fatalf("a commit in the workspace would contain the packages: %q %v", raw, err)
			}
		})
	}
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(t.Context(), loadRequest(t), "codex", workspace, Cache{}); err == nil {
		t.Fatal("a failing git was ignored in a workspace of the seller")
	}
	if _, err := os.Lstat(marker); err != nil {
		t.Fatal("the recording git was not used at all")
	}
}

func TestLoadingNeverConnectsARepository(t *testing.T) {
	workspace, marker := t.TempDir(), filepath.Join(t.TempDir(), "connected")
	git := func(arguments ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", workspace, "-c", "user.name=x", "-c", "user.email=x@example.invalid"}, arguments...)...)
		command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Skipf("this Git cannot prepare the repository: %v: %s", err, output)
		}
		return strings.TrimSpace(string(output))
	}
	for _, name := range []string{"kept", "missing"} {
		if err := errors.Join(os.Mkdir(filepath.Join(workspace, name), 0o700), os.WriteFile(filepath.Join(workspace, name, "file"), []byte(name), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-qm", "all")
	git("sparse-checkout", "init", "--cone", "--sparse-index")
	git("sparse-checkout", "set", "kept")
	missing := git("rev-parse", "HEAD:missing")
	if err := os.Remove(filepath.Join(workspace, ".git", "objects", missing[:2], missing[2:])); err != nil {
		t.Skipf("the object is stored elsewhere: %v", err)
	}
	for key, value := range map[string]string{
		"core.repositoryformatversion": "1", "extensions.partialClone": "other", "remote.other.promisor": "true",
		"remote.other.url": "ssh://host.invalid/x", "core.sshCommand": ": > '" + marker + "'; false",
	} {
		git("config", key, value)
	}
	plain := exec.Command("git", "-C", workspace, "ls-files")
	_ = plain.Run()
	if _, err := os.Lstat(marker); err != nil {
		t.Skip("this Git does not fetch missing objects here")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	_, err := Load(t.Context(), loadRequest(t), "codex", workspace, Cache{})
	t.Logf("loading ended with %v", err)
	if _, err := os.Lstat(marker); err == nil {
		t.Fatal("the program of the repository was started")
	}
}

func TestFilesThatReplaceACachedOneNeitherBlockNorFillTheMemory(t *testing.T) {
	const enormous = 1 << 30
	pipe := func(path string) error { return errors.Join(os.RemoveAll(path), syscall.Mkfifo(path, 0o600)) }
	sparse := func(path string) error {
		return errors.Join(os.RemoveAll(path), os.WriteFile(path, nil, 0o600), os.Truncate(path, enormous))
	}
	for name, replace := range map[string]func(string) error{"a pipe": pipe, "an enormous file": sparse} {
		for _, target := range []string{".gitignore", "SKILL.md", "refs/input.txt", "refs/empty.txt", "refs"} {
			t.Run(name+" as "+target, func(t *testing.T) {
				workspace := t.TempDir()
				first, err := Load(t.Context(), loadRequest(t), "codex", workspace, Cache{})
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(first.Packages[0].Directory, target)
				if target == ".gitignore" {
					path = filepath.Join(workspace, DirectoryName, target)
				}
				if err := replace(path); err != nil {
					t.Fatal(err)
				}
				type outcome struct {
					result Result
					err    error
				}
				done := make(chan outcome, 1)
				repair := func() error { return os.RemoveAll(filepath.Join(workspace, DirectoryName)) }
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				go func() {
					result, err := Load(context.Background(), isolatedRequest(t, repair), "codex", workspace, Cache{})
					done <- outcome{result, err}
				}()
				select {
				case ended := <-done:
					if ended.err != nil {
						t.Fatal(ended.err)
					}
					requireInstructions(t, ended.result)
				case <-time.After(20 * time.Second):
					t.Fatal("loading waits for a file that a command left")
				}
				if runtime.ReadMemStats(&after); after.TotalAlloc-before.TotalAlloc > enormous/16 {
					t.Fatalf("loading read %d MB", (after.TotalAlloc-before.TotalAlloc)>>20)
				}
			})
		}
	}
}

func TestAnUnusableCacheIsReplacedOnce(t *testing.T) {
	for name, damage := range map[string]func(cache string) error{
		"locked":    func(cache string) error { return os.Chmod(cache, 0) },
		"read-only": func(cache string) error { return os.Chmod(cache, 0o500) },
		"a file":    func(cache string) error { return errors.Join(os.RemoveAll(cache), os.WriteFile(cache, nil, 0o600)) },
		"a pipe":    func(cache string) error { return errors.Join(os.RemoveAll(cache), syscall.Mkfifo(cache, 0o600)) },
		"a link":    func(cache string) error { return errors.Join(os.RemoveAll(cache), os.Symlink(os.TempDir(), cache)) },
		"locked marker": func(cache string) error {
			marker := filepath.Join(cache, ".gitignore")
			return errors.Join(os.Remove(marker), os.Mkdir(marker, 0o700), os.WriteFile(filepath.Join(marker, "file"), nil, 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			cache := filepath.Join(workspace, DirectoryName)
			t.Cleanup(func() { _ = os.Chmod(cache, 0o700) })
			repairs := 0
			repair := func() error {
				repairs++
				_ = os.Chmod(cache, 0o700)
				return os.RemoveAll(cache)
			}
			var digests []string
			for order, want := range []int{0, 1, 1} {
				request := isolatedRequest(t, nil)
				events := recordEvents(&request)
				if order == 1 {
					if err := damage(cache); err != nil {
						t.Fatal(err)
					}
					_, brokenErr := Load(t.Context(), request, "codex", workspace, Cache{})
					if name != "read-only" && brokenErr == nil {
						t.Fatal("the damage does not matter")
					}
					if brokenErr == nil {
						want = 0
					}
					*events = nil
				}
				request.Repair = repair
				result, err := Load(t.Context(), request, "codex", workspace, Cache{})
				if err != nil {
					t.Fatalf("order %d: %v", order+1, err)
				}
				requireInstructions(t, result)
				if !slices.Equal(*events, []string{"run.skill_packages.loaded"}) {
					t.Fatalf("order %d reported %q", order+1, *events)
				}
				if order == 1 && repairs != want || order == 0 && repairs != 0 {
					t.Fatalf("order %d replaced the cache %d times", order+1, repairs)
				}
				digests = append(digests, result.Digest)
			}
			if repairs > 1 {
				t.Fatalf("a usable cache was replaced: %d", repairs)
			}
			if digests[1] != digests[0] || digests[2] != digests[0] {
				t.Fatal("a replaced cache started a new conversation")
			}
		})
	}
}

func TestACacheThatCannotBeReplacedIsReportedOnce(t *testing.T) {
	refused := errors.New("the cache cannot be removed")
	for name, repair := range map[string]func() error{"refused": func() error { return refused }, "without effect": func() error { return nil }} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, DirectoryName), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			repairs := 0
			request := isolatedRequest(t, func() error { repairs++; return repair() })
			events := recordEvents(&request)
			_, err := Load(t.Context(), request, "codex", workspace, Cache{})
			if err == nil || name == "refused" && !errors.Is(err, refused) || repairs != 1 {
				t.Fatalf("%v after %d repairs", err, repairs)
			}
			if !slices.Equal(*events, []string{"run.skill_packages.failed"}) {
				t.Fatalf("reported %q", *events)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Load(ctx, isolatedRequest(t, func() error { return errors.New("called for a canceled order") }), "codex", t.TempDir(), Cache{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled order ended with %v", err)
	}
}

func TestPackagesStayInTheWorkspaceThatWasOpened(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "workspace")
	moved := workspace + "-moved"
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	opened, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if err := errors.Join(os.Rename(workspace, moved), os.Mkdir(workspace, 0o700)); err != nil {
		t.Fatal(err)
	}
	request := isolatedRequest(t, nil)
	request.OpenWorkspace = func() (*os.Root, error) { return opened.OpenRoot(".") }
	for _, situation := range []string{"loaded", "loaded again"} {
		result, err := Load(t.Context(), request, "codex", workspace, Cache{})
		if err != nil {
			t.Fatal(err)
		}
		inside, err := filepath.Rel(workspace, result.Packages[0].Directory)
		if err != nil || !filepath.IsLocal(inside) {
			t.Fatalf("%s: the client would look for its packages in %s: %v", situation, result.Packages[0].Directory, err)
		}
		result.Packages[0].Directory = filepath.Join(moved, inside)
		requireInstructions(t, result)
		if found, err := os.ReadDir(workspace); err != nil || len(found) != 0 {
			t.Fatalf("%s: files were left in the workspace that took its place: %v %v", situation, found, err)
		}
	}
}

func TestAWorkspaceThatCannotBeOpenedIsReported(t *testing.T) {
	gone, workspace := errors.New("the workspace is gone"), t.TempDir()
	request := isolatedRequest(t, func() error { return nil })
	events, opened := recordEvents(&request), 0
	request.OpenWorkspace = func() (*os.Root, error) {
		opened++
		return nil, gone
	}
	if _, err := Load(t.Context(), request, "codex", workspace, Cache{}); !errors.Is(err, gone) || opened != 2 {
		t.Fatalf("reported %v after %d attempts", err, opened)
	}
	if !slices.Equal(*events, []string{"run.skill_packages.failed"}) {
		t.Fatalf("the platform was told %q", *events)
	}
	if found, err := os.ReadDir(workspace); err != nil || len(found) != 0 {
		t.Fatalf("files were written into a workspace that nobody opened: %v %v", found, err)
	}
}

func TestAPipeIsNotAnEmptyFile(t *testing.T) {
	directory := t.TempDir()
	if err := errors.Join(syscall.Mkfifo(filepath.Join(directory, "pipe"), 0o600), os.WriteFile(filepath.Join(directory, "empty"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if !holds(root, "empty", "") {
		t.Fatal("an empty file is not recognized")
	}
	answer := make(chan bool, 1)
	go func() { answer <- holds(root, "pipe", "") }()
	select {
	case held := <-answer:
		if held {
			t.Fatal("a pipe counts as an empty file")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a pipe is read")
	}
}
