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
		WorkingDirectory: "/home/fixture/50% done", Path: manager.DefaultPath(), HomeDir: "/home/fixture/50% done",
		ConfigDir: `/home/fixture/50% done/my "config"`, StopTimeout: 25 * time.Second,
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
		`Environment="HOME=/home/fixture/50%% done"`,
		`Environment="PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"`,
		`Environment="XDG_CONFIG_HOME=/home/fixture/50%% done/my \"config\""`,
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
		{Name: "alpha", Executable: "/bin/node\nExecStartPre=/bin/false", WorkingDirectory: "/home/x", Path: "/bin", HomeDir: "/home/x", ConfigDir: "/home/x/.config", StopTimeout: time.Second},
		{Name: "alpha", Executable: "relative/node", WorkingDirectory: "/home/x", Path: "/bin", HomeDir: "/home/x", ConfigDir: "/home/x/.config", StopTimeout: time.Second},
		{Name: "alpha", Executable: "/bin/node", WorkingDirectory: "/home/x\nUser=root", Path: "/bin", HomeDir: "/home/x", ConfigDir: "/home/x/.config", StopTimeout: time.Second},
		{Name: "alpha", Executable: "/bin/node", WorkingDirectory: "/home/x", Path: "/bin\nEnvironment=X=1", HomeDir: "/home/x", ConfigDir: "/home/x/.config", StopTimeout: time.Second},
		{Name: "alpha", Executable: "/bin/node", WorkingDirectory: "/home/x", Path: "/bin", HomeDir: "/home/x\nEnvironment=X=1", ConfigDir: "/home/x/.config", StopTimeout: time.Second},
		{Name: "alpha", Executable: "/bin/node", WorkingDirectory: "/home/x", Path: "/bin", HomeDir: "/home/x", ConfigDir: "relative", StopTimeout: time.Second},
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
	if err := manager.Stop(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	runner.results["systemctl --user disable"] = CommandResult{ExitCode: 1, Output: "Failed to disable unit: Unit file openlinker-agent-node-alpha.service does not exist."}
	runner.results["systemctl --user stop"] = CommandResult{ExitCode: 5, Output: "Failed to stop openlinker-agent-node-alpha.service: Unit openlinker-agent-node-alpha.service not loaded."}
	if err := manager.Stop(ctx, "alpha"); err != nil {
		t.Fatalf("stopping a unit that is neither enabled nor loaded failed: %v", err)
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
		"systemctl --user disable --now " + systemdUnitName,
		"systemctl --user stop " + systemdUnitName,
		"systemctl --user daemon-reload",
		"systemctl --user reset-failed " + systemdUnitName,
	}
	if got := strings.Join(runner.recorded(), "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s", got)
	}

	runner.results["systemctl --user stop"] = CommandResult{}
	if err := manager.Stop(ctx, "alpha"); err != nil {
		t.Fatalf("a unit without its file that the fallback stopped was reported as a failure: %v", err)
	}
	for _, failure := range []CommandResult{
		{ExitCode: 1, Output: "Failed to connect to bus: No medium found"},
		{ExitCode: 1, Output: "Failed to stop openlinker-agent-node-alpha.service: Access denied"},
		{ExitCode: -1},
	} {
		runner.results["systemctl --user disable"] = failure
		runner.results["systemctl --user stop"] = failure
		if err := manager.Stop(ctx, "alpha"); err == nil {
			t.Fatalf("a failed stop %#v was ignored", failure)
		}
	}
	runner.results["systemctl --user disable"], runner.results["systemctl --user stop"] = CommandResult{}, CommandResult{}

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
	if err != nil || state.Job != JobRunning || state.PID != 4242 || state.Detail != "running" || state.LastExit != "" {
		t.Fatalf("running state = %#v %v", state, err)
	}
	if got := runner.recorded(); got[0] != "systemctl --user show "+systemdUnitName+" --property=LoadState,ActiveState,SubState,MainPID,Result,ExecMainStatus" {
		t.Fatalf("state command = %v", got)
	}
	runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=loaded\nActiveState=activating\nSubState=auto-restart\nMainPID=0\nResult=exit-code\nExecMainStatus=1\n"}
	state, err = manager.State(ctx, "alpha")
	if err != nil || state.Job != JobUnsettled || state.PID != 0 || state.Detail != "activating (auto-restart)" || state.LastExit != "exit-code (status 1)" {
		t.Fatalf("restarting state = %#v %v", state, err)
	}
	runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nResult=signal\nExecMainStatus=9\n"}
	state, err = manager.State(ctx, "alpha")
	if err != nil || state.Job != JobStopped || state.Detail != "failed" || state.LastExit != "signal (status 9)" {
		t.Fatalf("failed state = %#v %v", state, err)
	}
	runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nResult=success\nExecMainStatus=0\n"}
	state, err = manager.State(ctx, "alpha")
	if err != nil || state.Job != JobStopped || state.Detail != "not loaded" || state.LastExit != "" {
		t.Fatalf("missing state = %#v %v", state, err)
	}
	runner.results["systemctl --user show"] = CommandResult{ExitCode: 1, Output: "Failed to connect to bus: No medium found"}
	if _, err = manager.State(ctx, "alpha"); err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Fatalf("bus failure = %v", err)
	}
	for label, output := range map[string]string{
		"no ActiveState":      "LoadState=loaded\nSubState=running\nMainPID=4242\n",
		"empty ActiveState":   "LoadState=loaded\nActiveState=\nSubState=running\nMainPID=4242\n",
		"unknown ActiveState": "LoadState=loaded\nActiveState=hibernating\nSubState=running\nMainPID=4242\n",
		"no LoadState":        "ActiveState=inactive\nSubState=dead\nMainPID=0\n",
		"empty answer":        "",
	} {
		runner.results["systemctl --user show"] = CommandResult{Output: output}
		if state, err := manager.State(ctx, "alpha"); err == nil {
			t.Fatalf("%s was read as a stopped service: %#v", label, state)
		}
	}
	for _, transitional := range []string{"activating", "reloading", "deactivating", "maintenance", "refreshing"} {
		for _, pid := range []string{"0", "4242"} {
			runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=loaded\nActiveState=" + transitional + "\nSubState=x\nMainPID=" + pid + "\nResult=success\nExecMainStatus=0\n"}
			if state, err := manager.State(ctx, "alpha"); err != nil || state.Job != JobUnsettled {
				t.Fatalf("%s with pid %s was read as %q: %v", transitional, pid, state.Job, err)
			}
		}
	}
	for label, output := range map[string]string{
		"active without a process":       "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=0\n",
		"active but exited":              "LoadState=loaded\nActiveState=active\nSubState=exited\nMainPID=0\n",
		"inactive with a process":        "LoadState=loaded\nActiveState=inactive\nSubState=dead\nMainPID=4242\n",
		"not found but still activating": "LoadState=not-found\nActiveState=deactivating\nSubState=stop-sigterm\nMainPID=4242\n",
	} {
		runner.results["systemctl --user show"] = CommandResult{Output: output}
		if state, err := manager.State(ctx, "alpha"); err != nil || state.Job != JobUnsettled {
			t.Fatalf("%s was read as %q: %v", label, state.Job, err)
		}
	}
	for label, output := range map[string]string{
		"missing MainPID": "LoadState=loaded\nActiveState=inactive\nSubState=dead\n",
		"invalid MainPID": "LoadState=loaded\nActiveState=inactive\nSubState=dead\nMainPID=not-a-number\n",
	} {
		runner.results["systemctl --user show"] = CommandResult{Output: output}
		if state, err := manager.State(ctx, "alpha"); err != nil || state.Job != JobUnsettled {
			t.Fatalf("%s was read as %q: %v", label, state.Job, err)
		}
	}
	for _, load := range []string{"masked", "error", "bad-setting", "stub", "merged", "hibernated"} {
		runner.results["systemctl --user show"] = CommandResult{Output: "LoadState=" + load + "\nActiveState=inactive\nSubState=dead\nMainPID=0\n"}
		if state, err := manager.State(ctx, "alpha"); err == nil {
			t.Fatalf("load state %s with an inactive unit permitted removal: %#v", load, state)
		}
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
