//go:build darwin || linux

package adapters

import (
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexrpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/imageinput"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/skillpackages"
)

func namesBelow(t *testing.T, root string) []string {
	t.Helper()
	var names []string
	if err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		names = append(names, path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return names
}

type nextSession struct {
	root   string
	before []string
}

func replaceWithoutWorkspace(t *testing.T, config ProviderConfig, run RunContext) nextSession {
	t.Helper()
	startAgain(t, config, run)
	workspaces, err := filepath.Glob(filepath.Join(config.SessionIsolation.Root, "*", "data", "workspace"))
	if err != nil || len(workspaces) != 1 {
		t.Fatalf("the next order works in %q: %v", workspaces, err)
	}
	if err := os.RemoveAll(workspaces[0]); err != nil {
		t.Fatal(err)
	}
	return nextSession{root: config.SessionIsolation.Root, before: namesBelow(t, config.SessionIsolation.Root)}
}

func (next nextSession) requireNoStart(t *testing.T, diagnostic string, err error) {
	t.Helper()
	const loss = "another one took its place"
	if !IsCleanupFailure(err) {
		t.Errorf("nobody was told that the session was replaced: %v", err)
	}
	if err != nil {
		diagnostic += "\n" + err.Error()
	}
	for line := range strings.Lines(strings.TrimSpace(diagnostic)) {
		if !strings.Contains(line, loss) && strings.TrimSpace(line) != context.Canceled.Error() {
			t.Errorf("the order went on in the session of the next one: %s", line)
		}
	}
	if after := namesBelow(t, next.root); !slices.Equal(after, next.before) {
		t.Errorf("the session of the next order changed from %q to %q", next.before, after)
	}
}

func waitUntilAnOrderAsksForItsMemory(t *testing.T) {
	t.Helper()
	stacks := make([]byte, 1<<20)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		for _, routine := range strings.Split(string(stacks[:runtime.Stack(stacks, true)]), "\n\n") {
			if strings.Contains(routine, "[sync.Mutex.Lock") && strings.Contains(routine, "/providersession.File.") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the order never asked for its memory")
		}
	}
}

func TestAnOrderThatLosesItsSessionWhileItWaitsForItsMemoryNeverStarts(t *testing.T) {
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			_, config := supervisedProvider(t, name, "", sessionsandbox.Limits{})
			run, done := isolationRun("recalled"), make(chan error, 1)
			release := holdUpEveryMemory(t)
			go func() {
				_, err := runAgent(t, config, run)
				done <- err
			}()
			waitUntilAnOrderAsksForItsMemory(t)
			next := replaceWithoutWorkspace(t, config, run)
			release()
			next.requireNoStart(t, "", <-done)
		})
	}
}

type changingInput struct {
	once   sync.Once
	change func()
}

func (input *changingInput) MarshalJSON() ([]byte, error) {
	input.once.Do(input.change)
	return []byte(`"task"`), nil
}

func TestAnOrderThatLosesItsSessionWhileItsTaskIsWrittenNeverStarts(t *testing.T) {
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			_, config := supervisedProvider(t, name, "", sessionsandbox.Limits{})
			run, next := isolationRun("written"), nextSession{}
			run.Input = &changingInput{change: func() { next = replaceWithoutWorkspace(t, config, isolationRun("written")) }}
			_, err := runAgent(t, config, run)
			next.requireNoStart(t, "", err)
		})
	}
}

func TestNoClientIsStartedInTheSessionOfTheNextOrder(t *testing.T) {
	agent := func(t *testing.T, config ProviderConfig) *preparedAgent {
		t.Helper()
		agent, err := prepareAgent(config, config.Workspace, sellerModelKey, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(agent.close)
		return agent
	}
	for name, way := range map[string]struct {
		provider string
		prepare  func(t *testing.T, config ProviderConfig) (start func() (diagnostic string, err error))
	}{
		"the agent of an order": {"acp", func(t *testing.T, config ProviderConfig) func() (string, error) {
			agent := agent(t, config)
			return func() (string, error) {
				_, err := agent.start(t.Context())
				return "", err
			}
		}},
		"an agent that is asked for its version": {"acp", func(t *testing.T, config ProviderConfig) func() (string, error) {
			agent := agent(t, config)
			return func() (string, error) {
				_, err := agent.version(t.Context())
				return "", err
			}
		}},
		"a tool sandbox that is checked": {"claude", func(t *testing.T, config ProviderConfig) func() (string, error) {
			return func() (string, error) { return runCheckCommand(t.Context(), config, []string{"--version"}, nil) }
		}},
		"a Codex that is asked for its settings": {"codex", func(t *testing.T, config ProviderConfig) func() (string, error) {
			return func() (string, error) {
				return "", askCodex(t.Context(), config, func(context.Context, *codexrpc.Client) error { return nil })
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_, config := supervisedProvider(t, way.provider, "", sessionsandbox.Limits{})
			run := isolationRun("prepared")
			prepared, closeSession, err := prepareIsolatedSession(t.Context(), config, run)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := closeSession(); !IsCleanupFailure(err) {
					t.Errorf("the lost session was closed with %v", err)
				}
			}()
			start := way.prepare(t, prepared)
			next := replaceWithoutWorkspace(t, config, run)
			diagnostic, err := start()
			next.requireNoStart(t, diagnostic, err)
		})
	}
}

func inlineImageRun(key string) RunContext {
	run := isolationRun(key)
	run.Input = map[string]any{"image_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(codexTestPNG)}
	return run
}

func withPackages(name string, run RunContext) RunContext {
	run.AgentID = "55555555-5555-4555-8555-555555555555"
	run.PackageSnapshot, run.Emit = testPackageSnapshot(name, "PRIVATE-INSTRUCTION"), func(string, any) error { return nil }
	return run
}

func replaceByATwin(t *testing.T, prepared ProviderConfig) (moved, twin string) {
	t.Helper()
	const lock = "session.lock"
	twin = filepath.Dir(prepared.SessionStore)
	moved = twin + "-moved"
	if err := errors.Join(os.Rename(twin, moved), os.Mkdir(twin, 0o700), os.Link(filepath.Join(moved, lock), filepath.Join(twin, lock))); err != nil {
		t.Fatal(err)
	}
	return moved, twin
}

func filesNamed(t *testing.T, root, directory string) []string {
	t.Helper()
	found := namesBelow(t, root)
	return slices.DeleteFunc(found, func(path string) bool {
		info, err := os.Lstat(path)
		return err != nil || !info.Mode().IsRegular() || !strings.Contains(path, string(filepath.Separator)+directory+string(filepath.Separator))
	})
}

func TestFilesForAClientAreStoredInTheDirectoryOfItsOwnSession(t *testing.T) {
	for name, supply := range map[string]func(t *testing.T, prepared ProviderConfig) (directory string, clean func() error){
		"skill packages": func(t *testing.T, prepared ProviderConfig) (string, func() error) {
			loaded, err := loadSkillPackages(t.Context(), withPackages("codex", isolationRun("supplied")), "codex", prepared.Workspace, prepared)
			if err != nil || len(loaded.LoadedSkillPackages) != 1 {
				t.Fatalf("loaded %d packages: %v", len(loaded.LoadedSkillPackages), err)
			}
			return skillpackages.DirectoryName, nil
		},
		"attachments": func(t *testing.T, prepared ProviderConfig) (string, func() error) {
			images, failure, err := materializeCodexImages(t.Context(), inlineImageRun("supplied"), prepared.Workspace, prepared)
			if failure != nil || err != nil {
				t.Fatalf("the image was not stored: %+v %v", failure, err)
			}
			return imageinput.DirectoryName, func() error { return removeCodexImages(images, prepared) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, config := supervisedProvider(t, "codex", "", sessionsandbox.Limits{})
			config.CodexImageInput = true
			prepared, closeSession, err := prepareIsolatedSession(t.Context(), config, isolationRun("supplied"))
			if err != nil {
				t.Fatal(err)
			}
			moved, twin := replaceByATwin(t, prepared)
			directory, clean := supply(t, prepared)
			if len(filesNamed(t, moved, directory)) == 0 {
				t.Errorf("nothing was stored in the directory that the order has opened")
			}
			if clean != nil {
				if err := clean(); err != nil || len(filesNamed(t, moved, directory)) != 0 {
					t.Errorf("the files were not removed again: %v", err)
				}
			}
			if err := closeSession(); err != nil {
				t.Error(err)
			}
			if names := namesBelow(t, twin); !slices.Equal(names, []string{twin, filepath.Join(twin, "session.lock")}) {
				t.Errorf("files were stored by their path: %q", names)
			}
		})
	}
}

func TestFilesForAClientNeverReachTheSessionOfTheNextOrder(t *testing.T) {
	for name, files := range map[string]struct {
		providers []string
		supply    func(t *testing.T, provider string, prepared ProviderConfig) error
	}{
		"skill packages": {isolatedProviders, func(t *testing.T, provider string, prepared ProviderConfig) error {
			_, err := loadSkillPackages(t.Context(), withPackages(provider, isolationRun("supplied")), provider, prepared.Workspace, prepared)
			return err
		}},
		"attachments": {[]string{"codex"}, func(t *testing.T, _ string, prepared ProviderConfig) error {
			_, failure, err := materializeCodexImages(t.Context(), inlineImageRun("supplied"), prepared.Workspace, prepared)
			if failure != nil {
				t.Errorf("the buyer was told %q", failure.Error.Message)
			}
			return err
		}},
	} {
		for _, provider := range files.providers {
			t.Run(provider+"/"+name, func(t *testing.T) {
				_, config := supervisedProvider(t, provider, "", sessionsandbox.Limits{})
				config.CodexImageInput = provider == "codex"
				run := isolationRun("supplied")
				prepared, closeSession, err := prepareIsolatedSession(t.Context(), config, run)
				if err != nil {
					t.Fatal(err)
				}
				startAgain(t, config, run)
				before := namesBelow(t, config.SessionIsolation.Root)
				if err := files.supply(t, provider, prepared); !IsCleanupFailure(err) {
					t.Errorf("nobody was told that the session was replaced: %v", err)
				}
				if err := closeSession(); !IsCleanupFailure(err) {
					t.Errorf("the lost session was closed with %v", err)
				}
				if after := namesBelow(t, config.SessionIsolation.Root); !slices.Equal(after, before) {
					t.Errorf("the session of the next order changed from %q to %q", before, after)
				}
			})
		}
	}
}
