//go:build darwin

package servicehost

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

const launchdRunning = `gui/501/ai.openlinker.agent-node.alpha = {
	active count = 1
	path = /Users/fixture/Library/LaunchAgents/ai.openlinker.agent-node.alpha.plist
	type = LaunchAgent
	state = running

	program = /usr/local/bin/openlinker-agent-node
	arguments = {
		/usr/local/bin/openlinker-agent-node
		service
		run
	}

	environment = {
		PATH => /usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin
	}

	domain = gui/501 [100017]
	runs = 2
	pid = 4242
	immediate reason = speculative
	forks = 0
	execs = 1
	last exit code = 1
}
`

const launchdWaiting = `gui/501/ai.openlinker.agent-node.alpha = {
	active count = 0
	state = spawn scheduled
	runs = 3
	last terminating signal = Killed: 9
	last exit code = (never exited)
}
`

func plistStrings(t *testing.T, raw []byte) []string {
	t.Helper()
	decoder := xml.NewDecoder(strings.NewReader(string(raw)))
	var values []string
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return values
		}
		if err != nil {
			t.Fatalf("plist is not well-formed XML: %v\n%s", err, raw)
		}
		switch value := token.(type) {
		case xml.Comment:
			t.Fatal("plist contains a comment")
		case xml.StartElement:
			if value.Name.Local == "true" || value.Name.Local == "false" {
				values = append(values, "<"+value.Name.Local+">")
			}
		case xml.CharData:
			if text := strings.TrimSpace(string(value)); text != "" {
				values = append(values, text)
			}
		}
	}
}

func TestLaunchdUnitDescribesALoginAgentThatRestartsAfterACrash(t *testing.T) {
	manager := newLaunchdManager("/Users/a&b <c>", 501, newFakeRunner().run)
	if got := manager.UnitPath("alpha"); got != "/Users/a&b <c>/Library/LaunchAgents/ai.openlinker.agent-node.alpha.plist" {
		t.Fatalf("unit path = %s", got)
	}
	if got := manager.LogFile("alpha"); got != "/Users/a&b <c>/Library/Logs/openlinker-agent-node/alpha.log" || manager.LogLocation("alpha") != got {
		t.Fatalf("log file = %s", got)
	}
	if manager.DefaultPath() != "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin" {
		t.Fatalf("default PATH = %s", manager.DefaultPath())
	}
	raw, err := manager.Unit(UnitSpec{
		Name: "alpha", Executable: "/opt/Open Linker/openlinker-agent-node", Arguments: []string{"service", "run", "--name", "alpha"},
		WorkingDirectory: "/Users/a&b <c>", Path: manager.DefaultPath(), StopTimeout: 25 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(plistStrings(t, raw), "|")
	want := strings.Join([]string{
		"Label", "ai.openlinker.agent-node.alpha",
		"ProgramArguments", "/opt/Open Linker/openlinker-agent-node", "service", "run", "--name", "alpha",
		"EnvironmentVariables", "PATH", "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		"WorkingDirectory", "/Users/a&b <c>",
		"RunAtLoad", "<true>",
		"KeepAlive", "SuccessfulExit", "<false>",
		"ExitTimeOut", "25",
		"StandardOutPath", "/Users/a&b <c>/Library/Logs/openlinker-agent-node/alpha.log",
		"StandardErrorPath", "/Users/a&b <c>/Library/Logs/openlinker-agent-node/alpha.log",
	}, "|")
	if got != want {
		t.Fatalf("plist values:\n%s\nwant:\n%s", got, want)
	}
	if !strings.HasPrefix(string(raw), "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC") {
		t.Fatalf("plist header: %s", raw)
	}
	for _, unsafe := range []UnitSpec{
		{Name: "alpha", Executable: "/bin/node\nextra", WorkingDirectory: "/Users/x", Path: "/bin", StopTimeout: time.Second},
		{Name: "alpha", Executable: "relative/node", WorkingDirectory: "/Users/x", Path: "/bin", StopTimeout: time.Second},
		{Name: "alpha", Executable: "/bin/node", WorkingDirectory: "/Users/x\x00", Path: "/bin", StopTimeout: time.Second},
	} {
		if _, err := manager.Unit(unsafe); err == nil {
			t.Fatalf("unsafe unit accepted: %#v", unsafe)
		}
	}
}

func TestLaunchdCommands(t *testing.T) {
	runner := newFakeRunner()
	manager := newLaunchdManager("/Users/fixture", 501, runner.run)
	ctx := context.Background()
	target := "gui/501/ai.openlinker.agent-node.alpha"
	if err := manager.Start(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Restart(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	runner.results["launchctl bootout"] = CommandResult{ExitCode: 3, Output: "Boot-out failed: 3: No such process"}
	if err := manager.Stop(ctx, "alpha"); err != nil {
		t.Fatalf("stopping an unloaded agent failed: %v", err)
	}
	if err := manager.Removed(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"launchctl bootstrap gui/501 /Users/fixture/Library/LaunchAgents/ai.openlinker.agent-node.alpha.plist",
		"launchctl kickstart -k " + target,
		"launchctl bootout " + target,
	}
	if got := strings.Join(runner.recorded(), "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s", got)
	}
	if advisories := manager.Advisories(ctx); len(advisories) != 0 {
		t.Fatalf("advisories = %v", advisories)
	}

	runner.results["launchctl bootstrap"] = CommandResult{ExitCode: 5, Output: "Bootstrap failed: 5: Input/output error"}
	if err := manager.Start(ctx, "alpha"); err == nil || !strings.Contains(err.Error(), "Bootstrap failed: 5") {
		t.Fatalf("bootstrap failure = %v", err)
	}
	runner.results["launchctl kickstart"] = CommandResult{ExitCode: 113, Output: "Could not find service"}
	if err := manager.Restart(ctx, "alpha"); err == nil || !strings.Contains(err.Error(), "Could not find service") {
		t.Fatalf("kickstart failure = %v", err)
	}
	runner.errors["launchctl"] = errors.New("exec: launchctl: not found")
	if err := manager.Start(ctx, "alpha"); err == nil {
		t.Fatal("a missing launchctl was ignored")
	}
	if err := manager.Stop(ctx, "alpha"); err == nil {
		t.Fatal("a missing launchctl was ignored while stopping")
	}
	if _, err := manager.State(ctx, "alpha"); err == nil {
		t.Fatal("a missing launchctl was ignored while reading the state")
	}
}

func TestLaunchdState(t *testing.T) {
	runner := newFakeRunner()
	manager := newLaunchdManager("/Users/fixture", 501, runner.run)
	ctx := context.Background()
	runner.results["launchctl print"] = CommandResult{Output: launchdRunning}
	state, err := manager.State(ctx, "alpha")
	if err != nil || !state.Active || state.PID != 4242 || state.Detail != "running" || state.LastExit != "exit code 1" {
		t.Fatalf("running state = %#v %v", state, err)
	}
	runner.results["launchctl print"] = CommandResult{Output: launchdWaiting}
	state, err = manager.State(ctx, "alpha")
	if err != nil || !state.Active || state.PID != 0 || state.Detail != "spawn scheduled" || state.LastExit != "signal Killed: 9" {
		t.Fatalf("waiting state = %#v %v", state, err)
	}
	runner.results["launchctl print"] = CommandResult{ExitCode: 113, Output: "Bad request.\nCould not find service \"ai.openlinker.agent-node.alpha\" in domain for user gui: 501"}
	state, err = manager.State(ctx, "alpha")
	if err != nil || state.Active || state.PID != 0 || state.Detail != "not loaded" {
		t.Fatalf("unloaded state = %#v %v", state, err)
	}
	if got := runner.recorded(); got[len(got)-1] != "launchctl print gui/501/ai.openlinker.agent-node.alpha" {
		t.Fatalf("state command = %v", got)
	}
}
