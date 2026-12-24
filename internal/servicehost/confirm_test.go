package servicehost

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func (fixture *testHost) installAlpha(t *testing.T, ctx context.Context) (InstallReport, error) {
	t.Helper()
	return fixture.Install(ctx, InstallOptions{
		Name: "alpha", EnvFile: fixture.envFile(t, testDataDirKey+"="+fixture.dataDir("alpha")),
	})
}

func (fixture *testHost) reportAndKeep(phases ...Phase) func() *Run {
	var run *Run
	fixture.manager.onStart = func(name string) {
		opened, err := fixture.OpenRun(name)
		if err != nil {
			panic(err)
		}
		for _, phase := range phases {
			opened.Report(phase, ReasonNone)
		}
		run = opened
	}
	return func() *Run { return run }
}

func TestInstallNeedsAnActiveMatchingLiveProcessBeforeItReportsConnected(t *testing.T) {
	for name, scenario := range map[string]struct {
		state    func(fixture *testHost) (UnitState, error)
		alive    bool
		fastFail bool
		message  string
	}{
		"the manager is restarting the job and reports no process": {alive: true, message: "service manager",
			state: func(*testHost) (UnitState, error) {
				return UnitState{Job: JobUnsettled, PID: 0, Detail: "activating (auto-restart)"}, nil
			}},
		"the manager reports the job as not active": {alive: true, message: "service manager",
			state: func(*testHost) (UnitState, error) {
				return UnitState{Job: JobStopped, PID: os.Getpid(), Detail: "inactive"}, nil
			}},
		"the manager cannot be asked": {alive: true, message: "service manager",
			state: func(*testHost) (UnitState, error) {
				return UnitState{}, errors.New("failed to connect to bus")
			}},
		"the manager runs another process": {alive: true, fastFail: true, message: "another process",
			state: func(*testHost) (UnitState, error) {
				return UnitState{Job: JobRunning, PID: os.Getpid() + 1, Detail: "running"}, nil
			}},
		"the reporting process is gone": {alive: false, fastFail: true, message: "exited",
			state: func(fixture *testHost) (UnitState, error) { return fixture.running(), nil }},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newTestHost(t)
			current := fixture.reportAndKeep(PhaseStarting, PhaseLocked, PhaseReady)
			fixture.ProcessAlive = func(int) bool { return scenario.alive }
			rollingBack := false
			fixture.manager.stateHook = func(string, int) (UnitState, error, bool) {
				if current() == nil || rollingBack {
					return UnitState{}, nil, false
				}
				state, err := scenario.state(fixture)
				return state, err, true
			}
			started := fixture.clock.Now()
			fixture.manager.onStop = func(string) { rollingBack = true }
			report, err := fixture.installAlpha(t, context.Background())
			if !errors.Is(err, ErrStartFailed) || report.Connected || !strings.Contains(err.Error(), scenario.message) {
				t.Fatalf("install without a confirmed live process = %#v, %v", report, err)
			}
			elapsed := fixture.clock.Now().Sub(started)
			if scenario.fastFail && elapsed >= fixture.StartTimeout {
				t.Fatalf("a conclusive failure waited %s", elapsed)
			}
			if !scenario.fastFail && elapsed < fixture.StartTimeout {
				t.Fatalf("an inconclusive answer was not retried until the limit (%s)", elapsed)
			}
			mustNotExist(t, fixture.manager.UnitPath("alpha"))
			if fixture.manager.count("stop alpha") == 0 {
				t.Fatal("the unconfirmed service was not stopped")
			}
		})
	}
}

func TestInstallRetriesInconclusiveManagerAnswersUntilOneConfirms(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseLocked, PhaseReady)
	fixture.manager.stateHook = func(_ string, call int) (UnitState, error, bool) {
		switch {
		case call <= 2:
			return UnitState{}, errors.New("temporary failure"), true
		case call <= 4:
			return UnitState{Job: JobUnsettled, PID: 0, Detail: "activating"}, nil, true
		}
		return UnitState{}, nil, false
	}
	started := fixture.clock.Now()
	report, err := fixture.installAlpha(t, context.Background())
	if err != nil || !report.Connected {
		t.Fatalf("install after inconclusive answers = %#v, %v", report, err)
	}
	if elapsed := fixture.clock.Now().Sub(started); elapsed >= fixture.StartTimeout || elapsed < 4*fixture.PollInterval {
		t.Fatalf("retries took %s", elapsed)
	}
}

func TestInstallDoesNotSucceedWhenItIsCancelledDuringTheManagerQuery(t *testing.T) {
	for _, phases := range [][]Phase{{PhaseStarting, PhaseLocked, PhaseReady}, {PhaseStarting, PhaseLocked}} {
		fixture := newTestHost(t)
		fixture.reportOnStart(phases...)
		ctx, cancel := context.WithCancel(context.Background())
		rollingBack := false
		fixture.manager.onStop = func(string) { rollingBack = true }
		fixture.manager.stateHook = func(string, int) (UnitState, error, bool) {
			if rollingBack {
				return UnitState{}, nil, false
			}
			cancel()
			return fixture.running(), nil, true
		}
		report, err := fixture.installAlpha(t, ctx)
		if !errors.Is(err, ErrStartFailed) || report.Connected {
			t.Fatalf("a cancelled install succeeded (%v): %#v, %v", phases, report, err)
		}
		mustNotExist(t, fixture.manager.UnitPath("alpha"))
	}
}

func TestInstallRereadsTheMarkerBeforeItCommitsSuccess(t *testing.T) {
	for label, phases := range map[string][]Phase{
		"ready":  {PhaseStarting, PhaseLocked, PhaseReady},
		"locked": {PhaseStarting, PhaseLocked},
	} {
		t.Run(label, func(t *testing.T) {
			fixture := newTestHost(t)
			current := fixture.reportAndKeep(phases...)
			started := fixture.clock.Now()
			rollingBack := false
			fixture.manager.onStop = func(string) { rollingBack = true }
			fixture.manager.stateHook = func(string, int) (UnitState, error, bool) {
				if current() == nil || rollingBack {
					return UnitState{}, nil, false
				}
				if label == "ready" || fixture.clock.Now().Sub(started) >= fixture.StartTimeout {
					current().Report(PhaseExited, ReasonStartFailed)
				}
				return fixture.running(), nil, true
			}
			report, err := fixture.installAlpha(t, context.Background())
			if !errors.Is(err, ErrStartFailed) || report.Connected || !strings.Contains(err.Error(), ReasonStartFailed.Description()) {
				t.Fatalf("an exit between verification and commit was missed: %#v, %v", report, err)
			}
			mustNotExist(t, fixture.manager.UnitPath("alpha"))
		})
	}
}

func TestInstallNeedsAnActiveProcessForALockedService(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseLocked)
	started := fixture.clock.Now()
	rollingBack := false
	fixture.manager.onStop = func(string) { rollingBack = true }
	fixture.manager.stateHook = func(string, int) (UnitState, error, bool) {
		if rollingBack || fixture.clock.Now().Sub(started) < fixture.StartTimeout {
			return UnitState{}, nil, false
		}
		return UnitState{Job: JobUnsettled, PID: 0, Detail: "activating (auto-restart)"}, nil, true
	}
	report, err := fixture.installAlpha(t, context.Background())
	if !errors.Is(err, ErrStartFailed) || report.Connected || !strings.Contains(err.Error(), "service manager") {
		t.Fatalf("a locked service without a process at the limit was accepted: %#v, %v", report, err)
	}
	mustNotExist(t, fixture.manager.UnitPath("alpha"))
}

func TestInstallFailsWhenTheReportingIdentityChanges(t *testing.T) {
	for name, change := range map[string]func(value *marker){
		"another process identity with the same pid": func(value *marker) { value.RunID = strings.Repeat("9", 32) },
		"another pid": func(value *marker) { value.PID++ },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newTestHost(t)
			fixture.reportOnStart(PhaseStarting, PhaseLocked)
			polls := 0
			rollingBack := false
			fixture.manager.onStop = func(string) { rollingBack = true }
			fixture.manager.stateHook = func(service string, _ int) (UnitState, error, bool) {
				if rollingBack {
					return UnitState{}, nil, false
				}
				polls++
				if polls == 3 {
					value := fixture.startMarker(t, service)
					change(&value)
					if err := writeMarker(fixture.ServiceDir(service), value.StartID, value); err != nil {
						panic(err)
					}
				}
				return fixture.running(), nil, true
			}
			started := fixture.clock.Now()
			report, err := fixture.installAlpha(t, context.Background())
			if !errors.Is(err, ErrStartFailed) || report.Connected || !strings.Contains(err.Error(), "changed") {
				t.Fatalf("a changed reporter was accepted: %#v, %v", report, err)
			}
			if fixture.clock.Now().Sub(started) >= fixture.StartTimeout {
				t.Fatal("a changed reporter was only noticed at the limit")
			}
			mustNotExist(t, fixture.manager.UnitPath("alpha"))
		})
	}
}

func TestInstallFailsWhenTheServiceRestartsDuringConfirmation(t *testing.T) {
	fixture := newTestHost(t)
	fixture.reportOnStart(PhaseStarting, PhaseLocked)
	polls := 0
	rollingBack := false
	fixture.manager.onStop = func(string) { rollingBack = true }
	fixture.manager.stateHook = func(string, int) (UnitState, error, bool) {
		if rollingBack {
			return UnitState{}, nil, false
		}
		polls++
		if polls < 5 {
			return fixture.running(), nil, true
		}
		return UnitState{Job: JobRunning, PID: os.Getpid() + 7, Detail: "running"}, nil, true
	}
	started := fixture.clock.Now()
	report, err := fixture.installAlpha(t, context.Background())
	if !errors.Is(err, ErrStartFailed) || report.Connected {
		t.Fatalf("a restart during confirmation was accepted: %#v, %v", report, err)
	}
	if fixture.clock.Now().Sub(started) >= fixture.StartTimeout {
		t.Fatal("a restart during confirmation was only noticed at the limit")
	}
	mustNotExist(t, fixture.manager.UnitPath("alpha"))
}
