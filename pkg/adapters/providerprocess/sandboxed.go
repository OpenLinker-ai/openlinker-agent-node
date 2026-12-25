package providerprocess

import (
	"errors"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
)

type SandboxScope struct {
	Writable string
	Hidden   string
	Lock     *appfiles.Lock
}

var (
	ErrSandboxCheckUnavailable = errors.New("this system cannot report which processes belong to a session sandbox")
	ErrSandboxCleanup          = errors.New("session processes could not be confirmed stopped")
)
