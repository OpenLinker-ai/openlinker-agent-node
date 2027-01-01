//go:build darwin || linux

package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/sandboxprobe"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

const (
	holdThePipe = `open my $held, ">", "held"; open my $ready, ">", "ready"; print $ready "yes"; close $ready; sleep 60`
	quietly     = ` </dev/null >/dev/null 2>&1`
	untilReady  = "\nwhile [ ! -s ready ]; do /bin/sleep 0.01; done\n"
)

func pipeIn(t *testing.T, workspace string) *sandboxprobe.Pipe {
	t.Helper()
	pipe := sandboxprobe.OpenPipe(filepath.Join(workspace, "held"))
	if pipe == nil {
		t.Fatal("no pipe can be created in the workspace")
	}
	t.Cleanup(pipe.Close)
	return pipe
}

func pipeOfSession(t *testing.T, config ProviderConfig, run RunContext) *sandboxprobe.Pipe {
	t.Helper()
	prepared, closeSession, err := prepareIsolatedSession(context.Background(), config, run)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeSession(); err != nil {
			t.Fatal(err)
		}
	}()
	return pipeIn(t, prepared.Workspace)
}

func sandboxOfCommand(t *testing.T, provider string) string {
	t.Helper()
	switch {
	case provider == "acp":
		return ""
	case runtime.GOOS == "darwin":
		return `/usr/bin/sandbox-exec -p "(version 1)(allow default)(deny file-read* file-write* (literal \"$(cd ../.. && pwd -P)/session.lock\"))" `
	}
	requireAgentSandbox(t)
	return `bwrap --unshare-user --unshare-pid --dev-bind / / --bind "$(pwd -P)" "$(pwd -P)" `
}

func detachedCommand(t *testing.T, provider string) string {
	t.Helper()
	return sandboxOfCommand(t, provider) + `/usr/bin/perl -MPOSIX -e 'exit if fork; POSIX::setsid(); exit if fork; ` + holdThePipe + `'` + quietly + untilReady
}

func cancelWhenReady(t *testing.T, config ProviderConfig, run RunContext) error {
	t.Helper()
	provider, err := NewProvider(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := provider.Run(ctx, run)
		done <- err
	}()
	sessionFile(t, config, "ready")
	cancel()
	return <-done
}

func TestIsolatedRunsLeaveNoDetachedToolProcess(t *testing.T) {
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			run := isolationRun("detached")
			_, config := supervisedProvider(t, name, detachedCommand(t, name), sessionsandbox.Limits{})
			held := pipeOfSession(t, config, run)
			deliver(t, config, run)
			if held.Held(0) {
				t.Fatal("a detached command outlived its order")
			}
		})
		t.Run(name+"/canceled", func(t *testing.T) {
			run := isolationRun("detached")
			_, config := supervisedProvider(t, name, detachedCommand(t, name)+"exec /bin/sleep 30", sessionsandbox.Limits{})
			held := pipeOfSession(t, config, run)
			if err := cancelWhenReady(t, config, run); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation was lost: %v", err)
			}
			if held.Held(0) {
				t.Fatal("a detached command outlived its canceled order")
			}
		})
	}
}

func TestTheNextOrderWaitsUntilACanceledOneHasEnded(t *testing.T) {
	const onlyTheFirstKeepsWorking = "if [ ! -e interrupted ]; then : > interrupted; printf yes > ready; exec /bin/sleep 30; fi"
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			run := isolationRun("again")
			provider, config := supervisedProvider(t, name, onlyTheFirstKeepsWorking, sessionsandbox.Limits{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := provider.Run(ctx, run)
				done <- err
			}()
			sessionFile(t, config, "ready")
			cancel()
			next, nextErr := runAgent(t, config, run)
			if err := <-done; !errors.Is(err, context.Canceled) || IsCleanupFailure(err) {
				t.Fatalf("cancellation was lost: %v", err)
			}
			if nextErr != nil || next.Status != "success" {
				t.Fatalf("the next order did not work: %v %+v", nextErr, next.Error)
			}
		})
	}
}

func TestCanceledRunsEndCommandsThatAreNotInTheirSandboxYet(t *testing.T) {
	const starting = `/usr/bin/perl -MPOSIX -e 'POSIX::setsid(); ` + holdThePipe + `'` + quietly + " &" + untilReady + "exec /bin/sleep 30"
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			run := isolationRun("starting")
			_, config := supervisedProvider(t, name, starting, sessionsandbox.Limits{})
			held := pipeOfSession(t, config, run)
			if err := cancelWhenReady(t, config, run); !errors.Is(err, context.Canceled) || IsCleanupFailure(err) {
				t.Fatalf("cancellation was lost: %v", err)
			}
			if held.Held(0) {
				t.Fatal("a command outlived the order that was canceled while it started")
			}
		})
	}
}

func TestCanceledAgentsWithoutIsolationLeaveNoCommandThatTheyStarted(t *testing.T) {
	const command = `perl -MPOSIX -e 'if (my $command = fork) { waitpid $command, 0; exit } POSIX::setsid(); ` + holdThePipe + `'`
	for name, test := range map[string]struct{ arguments, commands []string }{
		"the agent ends only the program it started itself": {commands: []string{command}},
		"the agent ends nothing":                            {commands: []string{command}, arguments: []string{"--ignore-cancel"}},
		"the agent starts another one after the notice":     {commands: []string{"echo yes > ready; sleep 1", command}, arguments: []string{"--ignore-cancel"}},
		"the agent goes on until it is ended":               {commands: []string{"echo yes > ready; sleep 2.2", command}, arguments: []string{"--ignore-cancel", "--ignore-eof"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := unisolatedAgentConfig(t, newModelService(t, nil).URL, test.arguments...)
			steps := []step{}
			for _, command := range test.commands {
				steps = append(steps, step{"run": command})
			}
			held := pipeIn(t, config.Workspace)
			provider, err := NewProvider(config)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := provider.Run(ctx, instructed(isolationRun("starting"), steps...))
				done <- err
			}()
			for deadline := time.Now().Add(20 * time.Second); !fileExists(filepath.Join(config.Workspace, "ready")); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the command never started")
				}
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) || IsCleanupFailure(err) {
				t.Fatalf("cancellation was lost: %v", err)
			}
			if held.Held(0) {
				t.Fatal("a command outlived its canceled order")
			}
		})
	}
}

func TestCrashedClientsLeaveNoCommandThatWasJustStarting(t *testing.T) {
	const entersLater = `/usr/bin/perl -MPOSIX -e 'POSIX::setsid(); open my $started, ">", "started"; print $started "yes"; close $started; select undef, undef, undef, 0.2; exec @ARGV' `
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			run := isolationRun("crash")
			crash := entersLater + sandboxOfCommand(t, name) + `/usr/bin/perl -e '` + holdThePipe + `'` + quietly + " &\nwhile [ ! -s started ]; do /bin/sleep 0.01; done\n" + `kill -KILL "$$"`
			provider, config := supervisedProvider(t, name, crash, sessionsandbox.Limits{})
			held := pipeOfSession(t, config, run)
			if result, err := provider.Run(context.Background(), run); err == nil && result.Error == nil {
				t.Fatalf("a crashed client delivered %+v", result)
			}
			for range 5 {
				if held.Held(0) {
					t.Fatal("a command outlived the client that crashed while it started")
				}
				time.Sleep(100 * time.Millisecond)
			}
			if name == "claude" {
				sessionFile(t, config, "ready")
			}
		})
	}
}

func TestCrashedClientsLeaveNoProgramOfTheirOwn(t *testing.T) {
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			run := isolationRun("crash")
			provider, config := supervisedProvider(t, name, `/usr/bin/perl -e '`+holdThePipe+`'`+quietly+" &"+untilReady+`kill -KILL "$$"`, sessionsandbox.Limits{})
			held := pipeOfSession(t, config, run)
			if result, err := provider.Run(context.Background(), run); err == nil && result.Error == nil {
				t.Fatalf("a crashed client delivered %+v", result)
			}
			sessionFile(t, config, "ready")
			if held.Held(0) {
				t.Fatal("a program of the client outlived it")
			}
		})
	}
}

func TestAnotherNodeCanEndTheClientOfARun(t *testing.T) {
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			run := isolationRun("recorded")
			provider, config := supervisedProvider(t, name, detachedCommand(t, name)+"exec /bin/sleep 30", sessionsandbox.Limits{})
			held := pipeOfSession(t, config, run)
			failed := make(chan bool, 1)
			go func() {
				result, err := provider.Run(context.Background(), run)
				failed <- err != nil || result.Error != nil
			}()
			workspace := filepath.Dir(sessionFile(t, config, "ready"))
			var raw []byte
			var record providerprocess.ProcessRecord
			for deadline := time.Now().Add(20 * time.Second); json.Unmarshal(raw, &record) != nil; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the running client was not recorded: %q", raw)
				}
				raw, _ = os.ReadFile(filepath.Join(workspace, "..", "..", "client.json"))
			}
			if ended, err := providerprocess.TerminateRecorded(record); err != nil || !ended {
				t.Fatalf("the record %s describes no running client: %v", raw, err)
			}
			if !<-failed {
				t.Fatal("the client that was recorded is not the one that worked for the order")
			}
			if _, err := os.Lstat(filepath.Join(workspace, "..", "..", "client.json")); !errors.Is(err, os.ErrNotExist) || held.Held(0) {
				t.Fatalf("the ended order is still recorded or running: %v", err)
			}
		})
	}
}

func deleteSessions(config ProviderConfig) error {
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if err := os.RemoveAll(config.SessionIsolation.Root); err == nil || time.Now().After(deadline) {
			return err
		}
	}
}

func TestAnOrderWhoseSessionWasDeletedIsReportedAndTheNextOneWorks(t *testing.T) {
	const untilRemoved = "echo yes > ready\nwhile [ -e ready ]; do /bin/sleep 0.01; done"
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			provider, config := supervisedProvider(t, name, untilRemoved, sessionsandbox.Limits{})
			order := func(remove func(ready string) error) error {
				done := make(chan error, 1)
				go func() {
					result, err := provider.Run(context.Background(), isolationRun("deleted"))
					if err == nil && result.Error != nil {
						err = errors.New(result.Error.Message)
					}
					done <- err
				}()
				if err := remove(sessionFile(t, config, "ready")); err != nil {
					t.Fatal(err)
				}
				return <-done
			}
			if err := order(func(string) error { return deleteSessions(config) }); !IsCleanupFailure(err) {
				t.Fatalf("nobody was told that the programs of this order could not be checked: %v", err)
			}
			if err := order(os.Remove); err != nil {
				t.Fatalf("the next order did not start afresh: %v", err)
			}
		})
	}
}

func startAgain(t *testing.T, config ProviderConfig, run RunContext) *sandboxprobe.Pipe {
	t.Helper()
	if err := deleteSessions(config); err != nil {
		t.Fatal(err)
	}
	return pipeOfSession(t, config, run)
}

func TestAnOrderThatLostItsSessionNeverTouchesTheNextOne(t *testing.T) {
	const (
		first  = "if [ ! -e held ]; then echo yes > first; exec /bin/sleep 30; fi\n"
		second = "while [ ! -e finish ]; do /bin/sleep 0.01; done"
	)
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			run := isolationRun("overlapping")
			_, config := supervisedProvider(t, name, first+detachedCommand(t, name)+second, sessionsandbox.Limits{})
			if name != "acp" {
				config.HostAuthConcurrency = "client-managed"
			}
			provider, err := NewProvider(config)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			canceled, finished := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := provider.Run(ctx, run)
				canceled <- err
			}()
			sessionFile(t, config, "first")
			held := startAgain(t, config, run)
			go func() {
				result, err := provider.Run(context.Background(), run)
				if err == nil && result.Error != nil {
					err = errors.New(result.Error.Message)
				}
				finished <- err
			}()
			workspace := filepath.Dir(sessionFile(t, config, "ready"))
			cancel()
			if err := <-canceled; !IsCleanupFailure(err) {
				t.Errorf("nobody was told that the programs of this order could not be checked: %v", err)
			}
			if !held.Held(0) {
				t.Error("a command of the next order was ended")
			}
			if err := os.WriteFile(filepath.Join(workspace, "finish"), nil, 0o600); err != nil {
				t.Error(err)
			}
			if err := <-finished; err != nil {
				t.Errorf("the next order did not deliver: %v", err)
			}
			if held.Held(0) {
				t.Error("a command outlived its order")
			}
		})
	}
}

var stopsEarly = map[string]func(t *testing.T) (config ProviderConfig, steps []step){
	"codex": func(t *testing.T) (ProviderConfig, []step) {
		config := isolationConfig(t, "codex")
		config.Bin = codexFixtureClient(t, "", "message-limit")
		return config, nil
	},
	"acp": func(t *testing.T) (ProviderConfig, []step) {
		return agentConfig(t, "https://model.invalid"), []step{{"say": "half of the work"}, {"run": "true"}, {"stop": "max_turn_requests"}}
	},
}

func codexFixtureClient(t *testing.T, prelude, scenario string) string {
	t.Helper()
	directory := t.TempDir()
	client := filepath.Join(directory, "codex")
	if err := os.WriteFile(client, []byte("#!/bin/sh\n"+prelude+"\n"+codexFixtureLaunch(t, directory, scenario)), 0o700); err != nil {
		t.Fatal(err)
	}
	return client
}

func memories(t *testing.T, config ProviderConfig) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(config.SessionIsolation.Root, "*", "native-session.json"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestAnOrderThatLostItsSessionIsNotRememberedInTheNextOne(t *testing.T) {
	for name, agent := range stopsEarly {
		t.Run(name, func(t *testing.T) {
			config, steps := agent(t)
			if result, err := runAgent(t, config, instructed(isolationRun("undisturbed"), steps...)); err != nil || result.Error == nil || len(memories(t, config)) != 1 {
				t.Fatalf("an unfinished order cannot be continued: %v %+v", err, result)
			}
			run, replaced := instructed(isolationRun("unfinished"), steps...), false
			run.Emit = func(kind string, _ any) error {
				if kind == "run.status.changed" && !replaced {
					replaced = true
					startAgain(t, config, run)
				}
				return nil
			}
			if result, err := runAgent(t, config, run); !IsCleanupFailure(err) || !replaced {
				t.Fatalf("nobody was told that the programs of this order could not be checked: %v %+v", err, result)
			}
			if found := memories(t, config); len(found) != 0 {
				t.Fatalf("the next order would continue a conversation it does not have: %q", found)
			}
		})
	}
}

func TestAnUnfinishedOrderThatCannotBeRememberedStillSaysWhyItEnded(t *testing.T) {
	for name, agent := range stopsEarly {
		t.Run(name, func(t *testing.T) {
			config, steps := agent(t)
			run := instructed(isolationRun("unfinished"), steps...)
			if result, err := runAgent(t, config, run); err != nil || result.Error == nil {
				t.Fatalf("an unfinished order cannot be continued: %v %+v", err, result)
			}
			memory := memories(t, config)[0]
			if err := errors.Join(os.Remove(memory), os.Mkdir(memory, 0o700)); err != nil {
				t.Fatal(err)
			}
			_, err := runAgent(t, config, run)
			if err == nil || !strings.Contains(err.Error(), "persist ") {
				t.Errorf("nobody was told that the order cannot be continued: %v", err)
			}
			var stopped *acpturn.Failure
			if !errors.Is(err, codexturn.ErrResponseMessageLimit) && !errors.As(err, &stopped) {
				t.Errorf("the reason why the order ended was lost: %v", err)
			}
		})
	}
}

func holdUpEveryMemory(t *testing.T) (release func()) {
	t.Helper()
	another := filepath.Join(t.TempDir(), "sessions.json")
	held, enough, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(released)
		_ = providersession.Update(another, func(*providersession.Store) bool {
			close(held)
			<-enough
			return false
		})
	}()
	<-held
	release = sync.OnceFunc(func() {
		close(enough)
		<-released
	})
	t.Cleanup(release)
	return release
}

func waitForFile(t *testing.T, path string, present bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); fileExists(path) != present; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: still waiting for present=%t", path, present)
		}
	}
}

func forgetfulClient(t *testing.T, name, prelude string) ProviderConfig {
	t.Helper()
	const forgotten = `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: fixture"]}`
	_, config := supervisedProvider(t, name, prelude+"\ncase \"$*\" in *--resume*) cat >/dev/null; echo '"+forgotten+"'; exit 0;; esac", sessionsandbox.Limits{})
	if name == "codex" {
		config.Bin = codexFixtureClient(t, prelude, "missing")
	}
	return config
}

func TestAnOrderThatLosesItsSessionAfterItsLastCheckLeavesTheNextOneAlone(t *testing.T) {
	const (
		untilRemoved  = "echo yes > ready\nwhile [ -e ready ]; do /bin/sleep 0.01; done"
		secondCleanup = time.Second
	)
	for _, name := range isolatedProviders {
		for situation, continues := range map[string]bool{"a new conversation": false, "a conversation the client has forgotten": true} {
			t.Run(name+"/"+situation, func(t *testing.T) {
				config, run := forgetfulClient(t, name, untilRemoved), isolationRun("replaced")
				order := func(finish func(ready string)) error {
					done := make(chan error, 1)
					go func() {
						result, err := runAgent(t, config, run)
						if err == nil && result.Error != nil {
							err = errors.New(result.Error.Message)
						}
						done <- err
					}()
					finish(sessionFile(t, config, "ready"))
					return <-done
				}
				remove := func(ready string) {
					if err := os.Remove(ready); err != nil {
						t.Fatal(err)
					}
				}
				var remembered []byte
				if continues {
					if err := order(remove); err != nil {
						t.Fatal(err)
					}
					var err error
					if remembered, err = os.ReadFile(memories(t, config)[0]); err != nil {
						t.Fatal(err)
					}
					if name == "acp" {
						config.ACPAgent = fixtureDefinition(t, "https://model.invalid", "--capabilities", "close")
					}
				}
				memory := ""
				err := order(func(ready string) {
					control := filepath.Join(filepath.Dir(ready), "..", "..")
					memory = filepath.Join(control, "native-session.json")
					client := filepath.Join(control, "client.json")
					waitForFile(t, client, true)
					release := holdUpEveryMemory(t)
					remove(ready)
					waitForFile(t, client, false)
					time.Sleep(secondCleanup)
					startAgain(t, config, run)
					if remembered != nil {
						if err := os.WriteFile(memory, remembered, 0o600); err != nil {
							t.Fatal(err)
						}
					}
					release()
				})
				if !IsCleanupFailure(err) {
					t.Errorf("nobody was told that the session was replaced: %v", err)
				}
				if after, _ := os.ReadFile(memory); string(after) != string(remembered) {
					t.Errorf("what the next order remembers was changed from %q to %q", remembered, after)
				}
			})
		}
	}
}

func TestAnOrderThatLosesItsSessionWhileItWaitsForTheLoginNeverStarts(t *testing.T) {
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			_, config := supervisedProvider(t, name, "", sessionsandbox.Limits{})
			path, err := hostAuthLockPath(config)
			if err != nil {
				t.Fatal(err)
			}
			another, err := appfiles.AcquireLock(path)
			if err != nil {
				t.Fatal(err)
			}
			run, waited := isolationRun("waiting"), false
			run.Emit = func(_ string, payload any) error {
				if text := payload.(map[string]any)["text"].(string); strings.HasPrefix(text, "Waiting ") && !waited {
					waited = true
					startAgain(t, config, run)
					return errors.Join(os.Remove(config.Bin), another.Release())
				}
				return nil
			}
			result, err := runAgent(t, config, run)
			if !IsCleanupFailure(err) || !waited {
				t.Errorf("nobody was told that the session was replaced: %v %+v", err, result)
			}
			if errors.Is(err, os.ErrNotExist) {
				t.Errorf("the client was to work in the session of the next order: %v", err)
			}
		})
	}
}
