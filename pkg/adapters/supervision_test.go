//go:build darwin || linux

package adapters

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func supervisedProvider(t *testing.T, name, prelude string, limits sessionsandbox.Limits) (Provider, ProviderConfig) {
	t.Helper()
	if name == "acp" {
		requireAgentSandbox(t)
	}
	config := clientConfig(t, name, prelude, limits)
	provider, err := NewProvider(config)
	if err != nil {
		t.Fatal(err)
	}
	return provider, config
}

func unsupervisedConfig(t *testing.T, name, prelude string) ProviderConfig {
	t.Helper()
	return withoutIsolation(t, clientConfig(t, name, prelude, sessionsandbox.Limits{}))
}

func clientConfig(t *testing.T, name, prelude string, limits sessionsandbox.Limits) ProviderConfig {
	t.Helper()
	config := isolationConfig(t, name)
	config.SessionIsolation.Limits = limits
	directory := t.TempDir()
	config.Bin = filepath.Join(directory, name)
	body := "#!/bin/sh\n" + prelude + "\n"
	switch name {
	case "acp":
		program := fixtureAgent(t)
		config.ACPAgent, config.ACPAPIKey = fixtureDefinition(t, "https://model.invalid"), sellerModelKey
		config.SessionIsolation.ReadPaths = []string{filepath.Dir(program)}
		body += "exec " + shellQuote(program) + " \"$@\"\n"
	case "codex":
		body += codexFixtureLaunch(t, directory, "ephemeral")
	default:
		body += "cat >/dev/null\nprintf '%s\\n' '{\"type\":\"result\",\"subtype\":\"success\",\"result\":\"final answer\",\"session_id\":\"fixture\"}'\n"
	}
	if err := os.WriteFile(config.Bin, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return config
}

var isolatedProviders = []string{"codex", "claude", "acp"}

func forEveryAdapter(t *testing.T, test func(t *testing.T, provider string, isolated bool)) {
	t.Helper()
	for _, provider := range isolatedProviders {
		t.Run(provider, func(t *testing.T) { test(t, provider, true) })
		t.Run(provider+" without isolation", func(t *testing.T) { test(t, provider, false) })
	}
}

func withoutIsolation(t *testing.T, config ProviderConfig) ProviderConfig {
	t.Helper()
	config.SessionIsolation = sessionsandbox.Config{}
	config.Workspace, config.SessionStore = t.TempDir(), filepath.Join(t.TempDir(), "sessions.json")
	return config
}

func codexFixtureLaunch(t *testing.T, directory, scenario string) string {
	t.Helper()
	fixture := filepath.Join(directory, "fixture")
	providertest.WriteCodexRPCFixture(t, fixture, scenario)
	aliases := `"${CODEX_HOME:-$HOME/.codex}/tmp/arg0/codex-arg0-fixture"`
	return "mkdir -p " + aliases + "\nln -sf " + shellQuote(fixture) + " " + aliases + "/codex-linux-sandbox\nexec " + shellQuote(fixture) + " \"$@\"\n"
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'" }

func sessionFile(t *testing.T, config ProviderConfig, name string) string {
	t.Helper()
	pattern := filepath.Join(config.Workspace, name)
	if config.SessionIsolation.Enabled() {
		pattern = filepath.Join(config.SessionIsolation.Root, "*", "data", "workspace", name)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if found, _ := filepath.Glob(pattern); len(found) == 1 {
			if info, err := os.Stat(found[0]); err == nil && info.Size() > 0 {
				return found[0]
			}
		}
	}
	t.Fatalf("the client never wrote %s", name)
	return ""
}

func TestAClientIsOnlyCleanedUpTwiceWhenItDidNotEndNormally(t *testing.T) {
	const canceled = "exec sleep 30"
	for script, cleanups := range map[string]int{"exit 0": 1, "exit 3": 2, "kill -KILL $$": 2, canceled: 2} {
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			command := exec.CommandContext(ctx, "/bin/sh", "-c", script)
			providerprocess.ConfigureTree(command)
			seen := 0
			exit, err := runProviderProcess(command, func(*os.Process) (func() error, error) {
				if script == canceled {
					cancel()
				}
				return func() error {
					seen++
					return nil
				}, nil
			})
			if err != nil || seen != cleanups || (exit == nil) != (cleanups == 1) {
				t.Fatalf("%d cleanups instead of %d: %v %v", seen, cleanups, exit, err)
			}
		})
	}
}

func TestAnotherProgramWithTheNumberOfAClientIsNeverEnded(t *testing.T) {
	const canceled = "exec sleep 30"
	for _, script := range []string{"exit 0", "exit 3", "kill -KILL $$", canceled} {
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			command := exec.CommandContext(ctx, "/bin/sh", "-c", script)
			providerprocess.ConfigureTree(command)
			intact := providertest.ReuseClientNumber(t, command)
			exit, err := runProviderProcess(command, func(*os.Process) (func() error, error) {
				if script == canceled {
					cancel()
				}
				return func() error { return nil }, nil
			})
			if err != nil || (exit == nil) != (script == "exit 0") {
				t.Fatalf("the client ended with %v %v", exit, err)
			}
			if !intact() {
				t.Fatal("a program that got the number of the client was ended in its place")
			}
		})
	}
}

func TestWhatAClientWithoutIsolationLeavesInItsGroupGoesOn(t *testing.T) {
	for _, end := range []string{"exit 0", "exit 3"} {
		t.Run(end, func(t *testing.T) {
			left := providertest.LeaveProgram(t)
			command := exec.CommandContext(context.Background(), "/bin/sh", "-c", left.Script+end)
			providerprocess.Configure(command)
			if exit, err := runProviderProcess(command, nil); err != nil || (exit == nil) != (end == "exit 0") {
				t.Fatalf("the client ended with %v %v", exit, err)
			}
			if !left.Runs(500 * time.Millisecond) {
				t.Fatal("a program that the seller lets run was ended with its client")
			}
		})
	}
}

func TestIsolatedRunsStopAtTheirResourceLimits(t *testing.T) {
	const grow = "(while :; do date +%s%N > beat.new; /bin/mv beat.new beat; /bin/sleep 0.05; done) &\nwhile [ ! -s beat ]; do /bin/sleep 0.01; done\n/bin/dd if=/dev/zero of=large bs=1048576 count=8 2>/dev/null\nwait"
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			provider, config := supervisedProvider(t, name, grow, sessionsandbox.Limits{MaxDiskBytes: 2 << 20})
			started := time.Now()
			result, err := provider.Run(context.Background(), isolationRun("limits"))
			if err != nil || result.Status != "failed" || result.Error == nil || result.Error.Code != "RESOURCE_LIMIT_EXCEEDED" || !strings.Contains(result.Error.Message, "2 MB") {
				t.Fatalf("limit was not reported: %v %+v", err, result)
			}
			if elapsed := time.Since(started); elapsed > 20*time.Second {
				t.Fatalf("limit took %s", elapsed)
			}
			requireQuiet(t, sessionFile(t, config, "beat"))
			if strings.Contains(result.Error.Message, config.SessionIsolation.Root) {
				t.Fatal("the message exposes a host path")
			}
		})
	}
}

func TestAStoppedOrderLeavesTheOtherOneRunning(t *testing.T) {
	const work = "if [ -s grows ]; then\n/bin/dd if=/dev/zero of=large bs=1048576 count=8 2>/dev/null\nexec /bin/sleep 30\nfi\necho started > started\nwhile [ ! -s finish ]; do /bin/sleep 0.05; done"
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			_, config := supervisedProvider(t, name, work, sessionsandbox.Limits{MaxDiskBytes: 2 << 20})
			if name != "acp" {
				config.HostAuthConcurrency = "client-managed"
			}
			provider, err := NewProvider(config)
			if err != nil {
				t.Fatal(err)
			}
			prepared, closeSession, err := prepareIsolatedSession(context.Background(), config, isolationRun("grows"))
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.WriteFile(filepath.Join(prepared.Workspace, "grows"), []byte("yes"), 0o600), closeSession()); err != nil {
				t.Fatal(err)
			}
			type outcome struct {
				result openlinker.RuntimeResult
				err    error
			}
			other := make(chan outcome, 1)
			go func() {
				result, err := provider.Run(context.Background(), isolationRun("other"))
				other <- outcome{result, err}
			}()
			started := sessionFile(t, config, "started")
			stopped, err := provider.Run(context.Background(), isolationRun("grows"))
			if err != nil || stopped.Error == nil || stopped.Error.Code != "RESOURCE_LIMIT_EXCEEDED" {
				t.Fatalf("the growing order was not stopped: %v %+v", err, stopped)
			}
			select {
			case early := <-other:
				t.Fatalf("the other order ended with it: %v %+v", early.err, early.result)
			default:
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(started), "finish"), []byte("yes"), 0o600); err != nil {
				t.Fatal(err)
			}
			if end := <-other; end.err != nil || end.result.Status != "success" {
				t.Fatalf("the other order did not finish: %v %+v", end.err, end.result)
			}
		})
	}
}

func TestIsolatedRunsCountTheClientProcessTree(t *testing.T) {
	const spread = "for i in 1 2 3 4 5 6 7 8; do /bin/sleep 30 & done\nwait"
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			provider, _ := supervisedProvider(t, name, spread, sessionsandbox.Limits{MaxProcesses: 4})
			result, err := provider.Run(context.Background(), isolationRun("processes"))
			if err != nil || result.Error == nil || result.Error.Code != "RESOURCE_LIMIT_EXCEEDED" || !strings.Contains(result.Error.Message, "4 processes") {
				t.Fatalf("the client's own processes were not counted: %v %+v", err, result)
			}
		})
	}
}

func TestIsolatedRunsDoNotStartWithoutFreeSpace(t *testing.T) {
	for _, name := range isolatedProviders {
		t.Run(name, func(t *testing.T) {
			provider, config := supervisedProvider(t, name, "echo started > started", sessionsandbox.Limits{MinFreeDiskBytes: math.MaxInt64})
			result, err := provider.Run(context.Background(), isolationRun("full"))
			if err != nil || result.Error == nil || result.Error.Code != "RESOURCE_LIMIT_EXCEEDED" {
				t.Fatalf("started without free space: %v %+v", err, result)
			}
			if found, _ := filepath.Glob(filepath.Join(config.SessionIsolation.Root, "*", "data", "workspace", "started")); len(found) != 0 {
				t.Fatal("the client was started")
			}
		})
	}
}

func TestSupervisionNeverRewritesOtherOutcomes(t *testing.T) {
	for _, name := range isolatedProviders {
		provider, _ := supervisedProvider(t, name, "", sessionsandbox.Limits{MaxDiskBytes: 1 << 30, MaxFileBytes: 1 << 30, MaxProcesses: 512, MaxMemoryBytes: 8 << 30, MinFreeDiskBytes: 1})
		result, err := provider.Run(context.Background(), isolationRun("normal"))
		if err != nil || result.Status != "success" {
			t.Fatalf("%s: a run within its limits failed: %v %+v", name, err, result)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if result, err := provider.Run(ctx, isolationRun("normal")); !errors.Is(err, context.Canceled) || result.Error != nil {
			t.Fatalf("%s: cancellation was reported as a limit: %v %+v", name, err, result)
		}
	}
}

func TestOnlyAnIsolatedCodexHasAStartLimit(t *testing.T) {
	for isolated, code := range map[bool]string{true: codeUnresponsive, false: ""} {
		config := isolationConfig(t, "codex")
		if !isolated {
			config.SessionIsolation, config.Workspace = sessionsandbox.Config{}, t.TempDir()
		}
		directory := t.TempDir()
		config.Bin = filepath.Join(directory, "codex")
		if err := os.WriteFile(config.Bin, []byte("#!/bin/sh\n"+codexFixtureLaunch(t, directory, "slow-start")), 0o700); err != nil {
			t.Fatal(err)
		}
		shortenStartLimits(t, 500*time.Millisecond)
		result, err := runAgent(t, config, isolationRun("slow start"))
		if err != nil || code == "" && result.Status != "success" || code != "" && (result.Error == nil || result.Error.Code != code) {
			t.Fatalf("isolated %v: %v %+v", isolated, err, result)
		}
	}
}

func TestProviderProcessCleanupFailureIsSeparateAndAlwaysReported(t *testing.T) {
	leftover := errors.Join(providerprocess.ErrSandboxCleanup, errors.New("fixture"))
	finished := 0
	command := exec.CommandContext(context.Background(), "/bin/sh", "-c", "exit 3")
	runErr, cleanupErr := runProviderProcess(command, func(process *os.Process) (func() error, error) {
		return func() error {
			finished++
			if command.ProcessState == nil {
				t.Error("cleanup ran before the client was reaped")
			}
			return leftover
		}, nil
	})
	var exit *exec.ExitError
	if !errors.As(runErr, &exit) || exit.ExitCode() != 3 || !errors.Is(cleanupErr, providerprocess.ErrSandboxCleanup) || finished != 1 {
		t.Fatalf("lost an outcome: run=%v cleanup=%v finished=%d", runErr, cleanupErr, finished)
	}
	refused := errors.New("refused")
	for _, finish := range []func() error{nil, func() error { return leftover }} {
		command = exec.CommandContext(context.Background(), "/bin/sleep", "30")
		configureProviderProcess(command)
		started := time.Now()
		runErr, cleanupErr := runProviderProcess(command, func(*os.Process) (func() error, error) { return finish, refused })
		if !errors.Is(runErr, refused) || command.ProcessState == nil || time.Since(started) > 10*time.Second || errors.Is(cleanupErr, leftover) != (finish != nil) {
			t.Fatalf("a refused client kept running, or nobody cleaned up after it: %v %v", runErr, cleanupErr)
		}
	}
	command = exec.Command(filepath.Join(t.TempDir(), "absent"))
	if runErr, cleanupErr := runProviderProcess(command, nil); runErr == nil || cleanupErr != nil {
		t.Fatalf("missing client: %v %v", runErr, cleanupErr)
	}
	for _, failure := range []error{errors.Join(codexturn.ErrProcessCleanup, leftover), leftover, codexturn.ErrProcessCleanup, acpturn.ErrProcessCleanup} {
		if !IsCleanupFailure(fmt.Errorf("client: %w", failure)) {
			t.Fatalf("hosts cannot recognize a cleanup failure: %v", failure)
		}
	}
	if IsCleanupFailure(context.Canceled) || IsCleanupFailure(nil) {
		t.Fatal("another outcome counts as a cleanup failure")
	}
}
