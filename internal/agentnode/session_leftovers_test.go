package agentnode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

var errRefusedByTheCheck = errors.New("refused by the check")

type leftoverAdapter struct {
	steps   []string
	stopped int
	failure error
}

func (*leftoverAdapter) Run(context.Context, any, RunContext) (any, error) { return nil, nil }

func (a *leftoverAdapter) StopLeftovers(context.Context) (int, error) {
	a.steps = append(a.steps, "leftovers")
	return a.stopped, a.failure
}

func (a *leftoverAdapter) Preflight(context.Context) error {
	a.steps = append(a.steps, "check")
	return errRefusedByTheCheck
}

func TestNodeStopsWhatAnEarlierNodeLeftBeforeItsCheck(t *testing.T) {
	broken := errors.New("synthetic cleanup failure")
	for name, test := range map[string]struct {
		stopped int
		failure error
		lines   []string
	}{
		"nothing is left":            {},
		"programs of two sessions":   {stopped: 2, lines: []string{"stopped programs that an earlier Node left running in 2 sessions"}},
		"one session fails":          {failure: broken, lines: []string{"synthetic cleanup failure"}},
		"one of several fails":       {stopped: 3, failure: broken, lines: []string{"in 3 sessions", "synthetic cleanup failure"}},
		"the Node is stopped by now": {failure: fmt.Errorf("stopped: %w", context.Canceled)},
	} {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			for _, logger := range []*log.Logger{log.New(&output, "", 0), nil} {
				adapter := &leftoverAdapter{stopped: test.stopped, failure: test.failure}
				if err := (&Node{Adapter: adapter, Logger: logger}).Start(t.Context()); !errors.Is(err, errRefusedByTheCheck) {
					t.Fatalf("the check was not reached: %v", err)
				}
				if !slices.Equal(adapter.steps, []string{"leftovers", "check"}) {
					t.Fatalf("steps: %q", adapter.steps)
				}
			}
			if lines := strings.Count(output.String(), "\n"); lines != len(test.lines) {
				t.Fatalf("%d lines instead of %d:\n%s", lines, len(test.lines), output.String())
			}
			for _, line := range test.lines {
				if !strings.Contains(output.String(), line) {
					t.Errorf("the log does not mention %q:\n%s", line, output.String())
				}
			}
		})
	}
}

func TestNativeAdaptersStopTheClientOfAKilledNode(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "acp"} {
		t.Run(provider, func(t *testing.T) {
			env := defaultIsolationEnv(t, provider)
			env["OPENLINKER_AGENT_NODE_SESSION_ROOT"] = filepath.Join(t.TempDir(), "sessions")
			node, err := NewFromEnvMap(env)
			if err != nil {
				t.Fatal(err)
			}
			session, err := sessionsandbox.OpenClient(t.Context(), loadedSessionConfig(t, env), "conversation")
			if err != nil {
				t.Fatal(err)
			}
			client := exec.Command("/bin/sleep", "60")
			if err := client.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			go func() { ended <- client.Wait() }()
			if err := errors.Join(session.RecordClient(client.Process), session.Close()); err != nil {
				t.Fatal(err)
			}
			stopped, err := node.Adapter.(leftoverStopper).StopLeftovers(t.Context())
			if err != nil || stopped != 1 {
				t.Errorf("stopped the leftovers of %d sessions: %v", stopped, err)
			}
			select {
			case <-ended:
			case <-time.After(time.Second):
				_ = client.Process.Kill()
				t.Error("the client of the killed Node is still running")
			}
		})
	}
}
