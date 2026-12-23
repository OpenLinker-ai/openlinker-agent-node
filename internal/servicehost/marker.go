package servicehost

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
)

type Phase string

const (
	PhaseStarting Phase = "starting"
	PhaseLocked   Phase = "locked"
	PhaseReady    Phase = "ready"
	PhaseExited   Phase = "exited"

	startRequestName  = "start-request"
	statusFileName    = "status.json"
	markerPrefix      = "start-"
	markerSuffix      = ".json"
	startIDLength     = 32
	maximumMarkerSize = 64 << 10
)

type marker struct {
	StartID   string    `json:"start_id,omitempty"`
	Phase     Phase     `json:"phase"`
	PID       int       `json:"pid"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

func markerName(id string) string {
	return markerPrefix + id + markerSuffix
}

func validStartID(id string) bool {
	if len(id) != startIDLength {
		return false
	}
	for index := 0; index < len(id); index++ {
		character := id[index]
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func writeMarker(dir, id string, value marker) error {
	if !validStartID(id) {
		return errors.New("invalid start identifier")
	}
	return appfiles.WritePrivateJSON(filepath.Join(dir, markerName(id)), value)
}

func readMarkerFile(path string) (marker, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maximumMarkerSize {
		return marker{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return marker{}, false
	}
	var value marker
	if appfiles.DecodeStrictJSON(raw, &value) != nil {
		return marker{}, false
	}
	return value, true
}

func readMarker(dir, id string) (marker, bool) {
	value, ok := readMarkerFile(filepath.Join(dir, markerName(id)))
	if !ok || value.StartID != id {
		return marker{}, false
	}
	return value, true
}

func clearStartFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == startRequestName || strings.HasPrefix(name, markerPrefix) && strings.HasSuffix(name, markerSuffix) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func consumeStartRequest(dir string) string {
	path := filepath.Join(dir, startRequestName)
	info, err := os.Lstat(path)
	if err != nil {
		return ""
	}
	defer os.Remove(path)
	if !info.Mode().IsRegular() || info.Size() > startIDLength+2 {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	id := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if !validStartID(id) {
		return ""
	}
	return id
}

type Run struct {
	dir         string
	startID     string
	environment Environment
	now         func() time.Time
}

func (host *Host) OpenRun(name string) (*Run, error) {
	if err := host.supported(); err != nil {
		return nil, err
	}
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	dir := host.ServiceDir(name)
	raw, err := os.ReadFile(host.EnvPath(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("service %q: %w (%s is missing)", name, ErrNotInstalled, host.EnvPath(name))
	}
	if err != nil {
		return nil, fmt.Errorf("service %q: read %s: %w", name, EnvFileName, err)
	}
	environment, err := ParseEnvironment(raw)
	if err != nil {
		return nil, fmt.Errorf("service %q: %s: %w", name, host.EnvPath(name), err)
	}
	now := host.Now
	if now == nil {
		now = time.Now
	}
	return &Run{dir: dir, startID: consumeStartRequest(dir), environment: environment, now: now}, nil
}

func (run *Run) Environment() Environment {
	return run.environment
}

func (run *Run) Report(phase Phase, reason string) {
	value := marker{Phase: phase, PID: os.Getpid(), Reason: reason, UpdatedAt: run.now().UTC()}
	_ = appfiles.WritePrivateJSON(filepath.Join(run.dir, statusFileName), value)
	if run.startID != "" {
		value.StartID = run.startID
		_ = writeMarker(run.dir, run.startID, value)
	}
}
