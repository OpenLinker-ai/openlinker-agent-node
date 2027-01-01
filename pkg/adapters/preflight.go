package adapters

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentsandbox"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerpreflight"
)

const MinimumCodexVersion = providerpreflight.MinimumCodexVersion
const MinimumClaudeVersion = providerpreflight.MinimumClaudeVersion

type isolationMinimum struct{ client, version, hole string }

var systemNames = map[string]string{"darwin": "macOS", "linux": "Linux"}

var isolationMinimums = map[string]map[string]isolationMinimum{
	"darwin": {
		"codex":  {client: "Codex", version: "0.156.0", hole: "leaves shared temporary files open to every task"},
		"claude": {client: "Claude Code", version: "2.1.323", hole: "lets every task read the start arguments and environment of other programs"},
	},
	"linux": {
		"claude": {client: "Claude Code", version: "2.1.323", hole: "runs programs named by a Git repository that an earlier task left in its workspace, outside of the sandbox"},
	},
}

func CheckProviderCLI(ctx context.Context, c ProviderConfig) (string, error) {
	if c.Provider == "acp" {
		return checkAgentProgram(ctx, c)
	}
	return providerpreflight.Check(ctx, providerpreflight.Config{Provider: c.Provider, Bin: c.Bin, Env: c.Env})
}

func checkNativeToolSandbox(ctx context.Context, c ProviderConfig) (limitations []string, err error) {
	if c.Provider == "acp" {
		if err := agentsandbox.Available(ctx); err != nil {
			return nil, err
		}
		if _, err := CheckProviderCLI(ctx, c); err != nil {
			return nil, err
		}
		return enforceToolSandbox(ctx, c)
	}
	c, err = withNativeClientEnvironment(c)
	if err != nil {
		return nil, err
	}
	version, err := CheckProviderCLI(ctx, c)
	if err != nil {
		return nil, err
	}
	if err := requireIsolationVersion(c.Provider, runtime.GOOS, version); err != nil {
		return nil, err
	}
	if err := checkSandboxDependencies(ctx, c.Provider); err != nil {
		return nil, err
	}
	return enforceToolSandbox(ctx, c)
}

func requireIsolationVersion(provider, system, version string) error {
	minimum, known := isolationMinimums[system][provider]
	if !known || providerpreflight.AtLeast(version, minimum.version) {
		return nil
	}
	return fmt.Errorf("native session isolation on %s requires %s %s or newer because %s %s %s; upgrade %s and start the Node again",
		systemNames[system], minimum.client, minimum.version, minimum.client, version, minimum.hole, minimum.client)
}

func checkSandboxDependencies(ctx context.Context, provider string) error {
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			return errors.New("native session isolation requires macOS sandbox-exec")
		}
		return nil
	}
	dependencies := []string{"bwrap"}
	if provider == "claude" {
		dependencies = append(dependencies, "socat", "rg")
	}
	for _, dependency := range dependencies {
		if _, err := exec.LookPath(dependency); err != nil {
			return fmt.Errorf("native session isolation requires %s; install it and start the Node again", dependency)
		}
	}
	probe := exec.CommandContext(ctx, "bwrap", "--unshare-user", "--unshare-net", "--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--", "/bin/true")
	if err := probe.Run(); err != nil {
		return errors.New("native sandbox requires working unprivileged user/network/PID namespaces")
	}
	return nil
}
