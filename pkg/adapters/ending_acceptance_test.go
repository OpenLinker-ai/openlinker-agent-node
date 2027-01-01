//go:build darwin || linux

package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/sandboxprobe"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

const (
	keepsWorking      = `[ -e ready ] || { exec 9> held; echo yes > ready; sleep 60; }`
	killedNodeSetting = "OPENLINKER_TEST_KILLED_NODE"
	cancelGroups      = 6
	cancelsAtOnce     = 4
	cancelSpread      = 60 * time.Millisecond
)

func requireReleased(t *testing.T, held *sandboxprobe.Pipe, limit time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if held.Held(0) {
			t.Fatal("a command outlived its order")
		}
	}
}

func cancelInstalledClient(t *testing.T, provider string, wait func(asked time.Time, ready string)) {
	t.Helper()
	config, run := installedClientConfig(t, provider), isolationRun("canceled")
	config.Timeout = time.Minute
	model := modelThatRuns(t, &config, keepsWorking)
	held := pipeOfSession(t, config, run)
	client, err := NewProvider(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.Run(ctx, run)
		done <- err
	}()
	select {
	case asked := <-model.called:
		wait(asked, filepath.Join(onlySessionWorkspace(t, config), "ready"))
	case err := <-done:
		t.Fatalf("the client ended before it was asked to run a command: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || IsCleanupFailure(err) {
		t.Fatalf("cancellation was lost: %v", err)
	}
	requireReleased(t, held, time.Second)
}

func TestInstalledClientsLeaveNoCommandBehindWhenCanceled(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			var mu sync.Mutex
			var starts []time.Duration
			started := 0
			t.Run("while the command runs", func(t *testing.T) {
				for number := range cancelsAtOnce {
					t.Run(fmt.Sprint(number+1), func(t *testing.T) {
						t.Parallel()
						cancelInstalledClient(t, provider, func(asked time.Time, ready string) {
							for !fileExists(ready) && time.Since(asked) < 20*time.Second {
								time.Sleep(time.Millisecond)
							}
							mu.Lock()
							defer mu.Unlock()
							starts = append(starts, time.Since(asked))
						})
					})
				}
			})
			if len(starts) != cancelsAtOnce {
				return
			}
			slices.Sort(starts)
			usual := starts[len(starts)/2]
			for group := range cancelGroups {
				t.Run(fmt.Sprintf("while the command starts %d", group+1), func(t *testing.T) {
					for number := range cancelsAtOnce {
						trial := time.Duration(number*cancelGroups + group)
						delay := max(0, usual-cancelSpread+trial*2*cancelSpread/(cancelGroups*cancelsAtOnce-1))
						t.Run(delay.Round(time.Millisecond).String(), func(t *testing.T) {
							t.Parallel()
							cancelInstalledClient(t, provider, func(asked time.Time, ready string) {
								time.Sleep(time.Until(asked.Add(delay)))
								mu.Lock()
								defer mu.Unlock()
								if fileExists(ready) {
									started++
								}
							})
						})
					}
				})
			}
			t.Logf("commands started after %v; %d of %d were running when they were canceled around that time", starts, started, cancelGroups*cancelsAtOnce)
		})
	}
}

type killedNode struct {
	Config ProviderConfig
	Input  any
}

func TestKilledNodeProcess(t *testing.T) {
	path := os.Getenv(killedNodeSetting)
	if path == "" {
		return
	}
	var node killedNode
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &node) != nil {
		t.Fatalf("cannot read the settings of the Node: %v", err)
	}
	run := isolationRun("killed")
	run.Input = node.Input
	result, err := runAgent(t, node.Config, run)
	t.Fatalf("the order ended before the Node was killed: %+v %v", result, err)
}

func continueAfterTheNodeWasKilled(t *testing.T, config ProviderConfig, input any, requests func() int) {
	t.Helper()
	config.SessionIsolation.TempRoot = temporaryRootOfLength(t, 19)
	run := isolationRun("killed")
	run.Input = input
	held := pipeOfSession(t, config, run)
	settings := filepath.Join(t.TempDir(), "node.json")
	if err := os.WriteFile(settings, []byte(jsonObject(killedNode{Config: config, Input: input})), 0o600); err != nil {
		t.Fatal(err)
	}
	node := exec.Command(os.Args[0], "-test.run=^TestKilledNodeProcess$")
	node.Env = append(os.Environ(), killedNodeSetting+"="+settings)
	if err := node.Start(); err != nil {
		t.Fatal(err)
	}
	sessionFile(t, config, "ready")
	_ = node.Process.Kill()
	_ = node.Wait()
	stopped, err := sessionsandbox.StopLeftovers(t.Context(), config.SessionIsolation)
	if err != nil {
		t.Fatal(err)
	}
	asked := requests()
	requireReleased(t, held, 2*time.Second)
	if later := requests(); later != asked {
		t.Errorf("the client of the killed Node asked the model %d more times", later-asked)
	}
	t.Logf("sessions with programs that the killed Node left running: %d", stopped)
	if output := deliver(t, config, run); output["summary"] != "the order is done" {
		t.Errorf("the conversation cannot go on: %v", output)
	}
}

func TestInstalledClientsEndAfterTheirNodeWasKilled(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			config := installedClientConfig(t, provider)
			config.Timeout = time.Minute
			model := modelThatRuns(t, &config, keepsWorking)
			continueAfterTheNodeWasKilled(t, config, "fixture:probe", model.requests)
		})
	}
	forEachInstalledAgent(t, isolatedInstalledAgent, func(t *testing.T, agent *installedAgent) {
		order := instructed(isolationRun("killed"), step{"shell": keepsWorking}, step{"say": "the order is done"})
		continueAfterTheNodeWasKilled(t, agent.config, order.Input, func() int { return len(agent.service.seen()) })
	})
}
