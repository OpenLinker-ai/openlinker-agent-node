package servicehost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testDataDirKey = "OPENLINKER_AGENT_NODE_DATA_DIR"

type fakeManager struct {
	mu          sync.Mutex
	unitDir     string
	defaultPath string
	logFile     string
	advisories  []string
	startErr    error
	restartErr  error
	stateErr    error
	onStart     func(name string)
	onStop      func(name string)
	stopKeeps   bool
	stateHook   func(name string, call int) (UnitState, error, bool)
	stateCalls  int
	active      map[string]bool
	pid         map[string]int
	lastExit    map[string]string
	calls       []string
}

func newFakeManager(root string) *fakeManager {
	return &fakeManager{
		unitDir:     filepath.Join(root, "units"),
		defaultPath: filepath.Join(root, "service-bin"),
		active:      map[string]bool{},
		pid:         map[string]int{},
		lastExit:    map[string]string{},
	}
}

func (manager *fakeManager) record(call string) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	manager.calls = append(manager.calls, call)
}

func (manager *fakeManager) recorded() []string {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	return append([]string(nil), manager.calls...)
}

func (manager *fakeManager) count(prefix string) int {
	total := 0
	for _, call := range manager.recorded() {
		if strings.HasPrefix(call, prefix) {
			total++
		}
	}
	return total
}

func (manager *fakeManager) UnitPath(name string) string {
	return filepath.Join(manager.unitDir, "fake."+name+".unit")
}

func (manager *fakeManager) Unit(spec UnitSpec) ([]byte, error) {
	return []byte(fmt.Sprintf("name=%s\nexecutable=%s\narguments=%s\nworkdir=%s\npath=%s\nhome=%s\nconfig=%s\nstop=%s\n",
		spec.Name, spec.Executable, strings.Join(spec.Arguments, " "), spec.WorkingDirectory, spec.Path, spec.HomeDir, spec.ConfigDir, spec.StopTimeout)), nil
}

func (manager *fakeManager) LogFile(name string) string {
	if manager.logFile == "" {
		return ""
	}
	return manager.logFile + "." + name
}

func (manager *fakeManager) LogLocation(name string) string { return "fake-log " + name }

func (manager *fakeManager) DefaultPath() string { return manager.defaultPath }

func (manager *fakeManager) Start(_ context.Context, name string) error {
	manager.record("start " + name)
	if manager.startErr != nil {
		return manager.startErr
	}
	manager.mu.Lock()
	manager.active[name] = true
	manager.pid[name] = os.Getpid()
	hook := manager.onStart
	manager.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	return nil
}

func (manager *fakeManager) Stop(_ context.Context, name string) error {
	manager.record("stop " + name)
	if manager.onStop != nil {
		manager.onStop(name)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if !manager.stopKeeps {
		manager.active[name] = false
		manager.pid[name] = 0
	}
	return nil
}

func (manager *fakeManager) Restart(_ context.Context, name string) error {
	manager.record("restart " + name)
	return manager.restartErr
}

func (manager *fakeManager) Removed(_ context.Context, name string) error {
	manager.record("removed " + name)
	return nil
}

func (manager *fakeManager) State(_ context.Context, name string) (UnitState, error) {
	manager.record("state " + name)
	manager.mu.Lock()
	manager.stateCalls++
	hook, call := manager.stateHook, manager.stateCalls
	manager.mu.Unlock()
	if hook != nil {
		if state, err, handled := hook(name, call); handled {
			return state, err
		}
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.stateErr != nil {
		return UnitState{}, manager.stateErr
	}
	state := UnitState{Job: JobStopped, PID: manager.pid[name], LastExit: manager.lastExit[name], Detail: "stopped"}
	if manager.active[name] {
		state.Job, state.Detail = JobRunning, "running"
	}
	return state, nil
}

func (manager *fakeManager) Advisories(context.Context) []string {
	return append([]string(nil), manager.advisories...)
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *fakeClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeClock) Sleep(duration time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(duration)
}

type testHost struct {
	*Host
	root    string
	manager *fakeManager
	clock   *fakeClock
	ids     []string
}

func newTestHost(t *testing.T) *testHost {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager := newFakeManager(root)
	clock := &fakeClock{now: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)}
	fixture := &testHost{root: root, manager: manager, clock: clock}
	sequence := 0
	fixture.Host = &Host{
		ConfigDir:  filepath.Join(root, "config"),
		HomeDir:    filepath.Join(root, "home"),
		Executable: filepath.Join(root, "bin", "openlinker-agent-node"),
		Manager:    manager,
		Validate: func(environment Environment) (Settings, error) {
			if _, invalid := environment.Lookup("TEST_INVALID"); invalid {
				return Settings{}, errors.New("TEST_INVALID must be a non-negative integer")
			}
			dataDir, _ := environment.Lookup(testDataDirKey)
			executable, _ := environment.Lookup("TEST_EXECUTABLE")
			return Settings{DataDir: dataDir, Executable: executable, ExecutableSetting: "TEST_EXECUTABLE"}, nil
		},
		DataDirKey:   testDataDirKey,
		Now:          clock.Now,
		Sleep:        clock.Sleep,
		ProcessAlive: func(int) bool { return true },
		NewStartID: func() (string, error) {
			sequence++
			id := fmt.Sprintf("%032x", sequence)
			fixture.ids = append(fixture.ids, id)
			return id, nil
		},
		StartTimeout: 30 * time.Second,
		StopTimeout:  10 * time.Second,
		PollInterval: 100 * time.Millisecond,
	}
	if err := os.MkdirAll(fixture.HomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func (fixture *testHost) envFile(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(fixture.root, fmt.Sprintf("input-%d.env", len(fixture.manager.recorded())+len(lines)))
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func (fixture *testHost) dataDir(name string) string {
	return filepath.Join(fixture.root, "data", name)
}

func (fixture *testHost) reportOnStart(phases ...Phase) {
	fixture.manager.onStart = func(name string) {
		run, err := fixture.OpenRun(name)
		if err != nil {
			panic(err)
		}
		for _, phase := range phases {
			reason := ReasonNone
			if phase == PhaseExited {
				reason = ReasonDataDirInUse
			}
			run.Report(phase, reason)
		}
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s must not exist: %v", path, err)
	}
}

func mustExist(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("%s must exist: %v", path, err)
	}
	return info
}

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (fixture *testHost) running() UnitState {
	return UnitState{Job: JobRunning, PID: os.Getpid(), Detail: "running"}
}

func (fixture *testHost) startMarker(t *testing.T, name string) marker {
	t.Helper()
	if len(fixture.ids) == 0 {
		t.Fatal("no start identifier was generated")
	}
	value, found := readMarker(fixture.ServiceDir(name), fixture.ids[len(fixture.ids)-1])
	if !found {
		t.Fatal("the service wrote no marker for this start")
	}
	return value
}
