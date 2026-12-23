//go:build linux

package servicehost

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const systemdUnitName = "openlinker-agent-node-alpha.service"

func TestSystemdUnitDescribesAUserServiceThatRestartsOnFailure(t *testing.T) {
	manager := newSystemdManager("/home/fixture/.config", "fixture", newFakeRunner().run)
	if got := manager.UnitPath("alpha"); got != "/home/fixture/.config/systemd/user/"+systemdUnitName {
		t.Fatalf("unit path = %s", got)
	}
	if manager.LogFile("alpha") != "" || manager.LogLocation("alpha") != "journalctl --user -u "+systemdUnitName {
		t.Fatalf("log location = %q %q", manager.LogFile("alpha"), manager.LogLocation("alpha"))
	}
	if manager.DefaultPath() != "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin" {
		t.Fatalf("default PATH = %s", manager.DefaultPath())
	}
	raw, err := manager.Unit(UnitSpec{
		Name: "alpha", Executable: `/opt/open "linker"/100%/$node`, Arguments: []string{"service", "run", "--name", "alpha"},
		WorkingDirectory: "/home/fixture/50% done", Path: manager.DefaultPath(), StopTimeout: 25 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"[Unit]",
		"Description=OpenLinker Agent Node (alpha)",
		"",
		"[Service]",
		"Type=simple",
		`ExecStart="/opt/open \"linker\"/100%%/$$node" "service" "run" "--name" "alpha"`,
		"WorkingDirectory=/home/fixture/50%% done",
		`Environment="PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"`,
		"Restart=on-failure",
		"RestartSec=5",
		"TimeoutStopSec=25",
		"KillMode=mixed",
		"",
		"[Install]",
		"WantedBy=default.target",
		"",
	}, "\n")
	if string(raw) != want {
		t.Fatalf("unit:\n%s\nwant:\n%s", raw, want)
	}
	for _, unsafe := range []UnitSpec{
		{Name: "alpha", Executable: "/bin/node\nExecStartPre=/bin/false", WorkingDirectory: "/home/x", Path: "/bin", StopTimeout: time.Second},
		{Name: "alpha", Executable: "relative/node", WorkingDirectory: "/home/x", Path: "/bin", StopTimeout: time.Second},
		{Name: "alpha", Executable: "/bin/node", WorkingDirectory: "/home/x\nUser=root", Path: "/bin", StopTimeout: time.Second},
		{Name: "alpha", Executable: "/bin/node", WorkingDirectory: "/home/x", Path: "/bin\nEnvironment=X=1", StopTimeout: time.Second},
	} {
		if _, err := manager.Unit(unsafe); err == nil {
			t.Fatalf("unsafe unit accepted: %#v", unsafe)
		}
	}
}

func TestSystemdCommands(t *testing.T) {
	runner := newFakeRunner()
	manager := newSystemdManager("/home/fixture/.config", "fixture", runner.run)
	ctx := context.Background()
	if err := manager.Start(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Restart(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	runner.results["systemctl --user disable"] = CommandResult{ExitCode: 1, Output: "Failed to disable unit: Unit file does not exist."}
	if err := manager.Stop(ctx, "alpha"); err != nil {
		t.Fatalf("stopping a missing unit failed: %v", err)
	}
	runner.results["systemctl --user reset-failed"] = CommandResult{ExitCode: 1, Output: "Unit not loaded."}
	if err := manager.Removed(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable --now " + systemdUnitName,
		"systemctl --user restart " + systemdUnitName,
		"systemctl --user disable --now " + systemdUnitName,
		"systemctl --user daemon-reload",
		"systemctl --user reset-failed " + systemdUnitName,
	}
	if got := strings.Join(runner.recorded(), "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s", got)
	}

	runner.results["systemctl --user enable"] = CommandResult{ExitCode: 1, Output: "Failed to connect to bus: No medium found"}
	if err := manager.Start(ctx, "alpha"); err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Fatalf("enable failure = %v", err)
	}
	runner.results["systemctl --user daemon-reload"] = CommandResult{ExitCode: 1, Output: "Failed to connect to bus"}
	runner.reset()
	if err := manager.Start(ctx, "alpha"); err == nil {
		t.Fatal("a failed daemon-reload was ignored")
	}
	if got := runner.recorded(); len(got) != 1 {
		t.Fatalf("the unit was enabled after a failed reload: %v", got)
	}
	runner.results["systemctl --user restart"] = CommandResult{ExitCode: 5, Output: "Unit not found."}
	if err := manager.Restart(ctx, "alpha"); err == nil || !strings.Contains(err.Error(), "Unit not found") {
		t.Fatalf("restart failure = %v", err)
	}
	runner.errors["systemctl"] = errors.New("exec: systemctl: not found")
	if err := manager.Stop(ctx, "alpha"); err == nil {
		t.Fatal("a missing systemctl was ignored while stopping")
	}
	if _, err := manager.State(ctx, "alpha"); err == nil {
		t.Fatal("a missing systemctl was ignored while reading the state")
	}
}

func TestSystemdState(t *testing.T) {
	runner := newFakeRunner()
	manager := newSystemdManager("/home/fixture/.config", "fixture", runner.run)
	ctx := context.Background()
	runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=4242\nResult=success\nExecMainStatus=0\n"}
	state, err := manager.State(ctx, "alpha")
	if err != nil || !state.Active || state.PID != 4242 || state.Detail != "running" || state.LastExit != "" {
		t.Fatalf("running state = %#v %v", state, err)
	}
	if got := runner.recorded(); got[0] != "systemctl --user show "+systemdUnitName+" --property=LoadState,ActiveState,SubState,MainPID,Result,ExecMainStatus" {
		t.Fatalf("state command = %v", got)
	}
	runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=loaded\nActiveState=activating\nSubState=auto-restart\nMainPID=0\nResult=exit-code\nExecMainStatus=1\n"}
	state, err = manager.State(ctx, "alpha")
	if err != nil || !state.Active || state.PID != 0 || state.Detail != "activating (auto-restart)" || state.LastExit != "exit-code (status 1)" {
		t.Fatalf("restarting state = %#v %v", state, err)
	}
	runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nResult=signal\nExecMainStatus=9\n"}
	state, err = manager.State(ctx, "alpha")
	if err != nil || state.Active || state.Detail != "failed" || state.LastExit != "signal (status 9)" {
		t.Fatalf("failed state = %#v %v", state, err)
	}
	runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nResult=success\nExecMainStatus=0\n"}
	state, err = manager.State(ctx, "alpha")
	if err != nil || state.Active || state.Detail != "not loaded" || state.LastExit != "" {
		t.Fatalf("missing state = %#v %v", state, err)
	}
	runner.results["systemctl --user show"] = CommandResult{ExitCode: 1, Output: "Failed to connect to bus: No medium found"}
	if _, err = manager.State(ctx, "alpha"); err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Fatalf("bus failure = %v", err)
	}
}

func TestSystemdLingerAdvisory(t *testing.T) {
	ctx := context.Background()
	for name, scenario := range map[string]struct {
		result CommandResult
		err    error
		want   []string
	}{
		"enabled":  {result: CommandResult{Output: "Linger=yes\n"}},
		"disabled": {result: CommandResult{Output: "Linger=no\n"}, want: []string{"lingering is off", "loginctl enable-linger fixture"}},
		"unknown":  {result: CommandResult{ExitCode: 1, Output: "Failed to get user: User ID 1000 is not logged in or lingering"}, want: []string{"could not be determined", "loginctl enable-linger fixture"}},
		"missing":  {err: errors.New("exec: loginctl: not found"), want: []string{"could not be determined", "loginctl enable-linger fixture"}},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			runner.results["loginctl"] = scenario.result
			if scenario.err != nil {
				runner.errors["loginctl"] = scenario.err
			}
			advisories := newSystemdManager("/home/fixture/.config", "fixture", runner.run).Advisories(ctx)
			if len(scenario.want) == 0 && len(advisories) != 0 {
				t.Fatalf("advisories = %v", advisories)
			}
			if len(scenario.want) != 0 {
				if len(advisories) != 1 {
					t.Fatalf("advisories = %v", advisories)
				}
				for _, fragment := range scenario.want {
					if !strings.Contains(advisories[0], fragment) {
						t.Fatalf("advisory %q lacks %q", advisories[0], fragment)
					}
				}
			}
			calls := runner.recorded()
			if len(calls) != 1 || calls[0] != "loginctl show-user fixture --property=Linger" {
				t.Fatalf("linger commands = %v", calls)
			}
		})
	}
}
