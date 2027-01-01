//go:build darwin || linux

package providertest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/sandboxprobe"
)

const leaveProgram = `exec 3>'DIRECTORY/program' 4>'DIRECTORY/client'
: >'DIRECTORY/started'
(while [ -p 'DIRECTORY/program' ]; do /bin/sleep 0.05; done) 4>&- </dev/null >/dev/null 2>&1 &
`

type Leftover struct {
	Script          string
	t               *testing.T
	client, program *sandboxprobe.Pipe
	started         string
}

func LeaveProgram(t *testing.T) *Leftover {
	t.Helper()
	directory := t.TempDir()
	left := &Leftover{
		Script: strings.ReplaceAll(leaveProgram, "DIRECTORY", directory), t: t, started: filepath.Join(directory, "started"),
		client: sandboxprobe.OpenPipe(filepath.Join(directory, "client")), program: sandboxprobe.OpenPipe(filepath.Join(directory, "program")),
	}
	if left.client == nil || left.program == nil {
		t.Fatal("no pipe can be created")
	}
	t.Cleanup(left.client.Close)
	t.Cleanup(left.program.Close)
	return left
}

func (left *Leftover) WaitForClient() {
	left.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if _, err := os.Stat(left.started); err == nil && !left.client.Held(0) {
			return
		}
	}
	left.t.Error("the client did not end")
}

func (left *Leftover) Runs(limit time.Duration) bool { return left.program.Held(limit) }
