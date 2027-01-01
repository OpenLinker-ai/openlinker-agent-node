//go:build !darwin && !linux

package agentsandbox

import (
	"context"
	"errors"
	"os/exec"
)

const (
	fileLimitUnit = 512
	systemLocale  = "C"
)

var (
	errUnsupported = errors.New("the agent sandbox requires macOS or Linux")
	readableSystem []string
)

func Available(context.Context) error { return errUnsupported }

func ModelEndpoint(string) (string, int) { return "", 0 }

func (sandbox Sandbox) temporaryDirectory() string { return sandbox.Temp }

func ownTasks() (int, error) { return 0, errUnsupported }

func taskAllowance(processes int) int { return processes }

func (sandbox Sandbox) launch(context.Context, string, []string) (*exec.Cmd, func() error, error) {
	return nil, nil, errUnsupported
}
