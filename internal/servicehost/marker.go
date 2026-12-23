package servicehost

import (
	"encoding/json"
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
)

type Reason string

const (
	ReasonNone                 Reason = ""
	ReasonStopped              Reason = "stopped"
	ReasonConfigurationInvalid Reason = "configuration_invalid"
	ReasonDataDirNotAbsolute   Reason = "data_dir_not_absolute"
	ReasonDataDirInUse         Reason = "data_dir_in_use"
	ReasonDataDirUnavailable   Reason = "data_dir_unavailable"
	ReasonEnvironmentRejected  Reason = "environment_rejected"
	ReasonStartFailed          Reason = "node_stopped_with_error"
	ReasonShutdownTimeout      Reason = "shutdown_timed_out"
	ReasonInstallIncomplete    Reason = "install_incomplete"
	ReasonUnknown              Reason = "unknown"
)

var reasonDescriptions = map[Reason]string{
	ReasonNone:                 "",
	ReasonStopped:              "stopped",
	ReasonConfigurationInvalid: "the configuration in service.env is invalid",
	ReasonDataDirNotAbsolute:   "the data directory setting is not an absolute path",
	ReasonDataDirInUse:         "the data directory is in use by another process",
	ReasonDataDirUnavailable:   "the data directory could not be opened",
	ReasonEnvironmentRejected:  "the service environment could not be applied",
	ReasonStartFailed:          "the Node stopped with an error; see the service log",
	ReasonShutdownTimeout:      "the shutdown timed out",
	ReasonInstallIncomplete:    "it did not serve because the installation was incomplete",
	ReasonUnknown:              "unknown; see the service log",
}

func (reason Reason) fixed() Reason {
	if _, known := reasonDescriptions[reason]; known {
		return reason
	}
	return ReasonUnknown
}

func (reason Reason) Description() string {
	return reasonDescriptions[reason.fixed()]
}

const (
	startRequestName   = "start-request"
	startClaimPrefix   = "start-claim-"
	pendingInstallName = "install.pending"
	statusFileName     = "status.json"
	markerPrefix       = "start-"
	markerSuffix       = ".json"
	startIDLength      = 32
	maximumMarkerSize  = 64 << 10
)

type marker struct {
	StartID   string    `json:"start_id,omitempty"`
	RunID     string    `json:"run_id,omitempty"`
	Phase     Phase     `json:"phase"`
	PID       int       `json:"pid"`
	Reason    Reason    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

type pendingInstall struct {
	StartID string `json:"start_id"`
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
	value.Reason = value.Reason.fixed()
	return appfiles.WritePrivateJSON(filepath.Join(dir, markerName(id)), value)
}

func readSmallFile(path string) ([]byte, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maximumMarkerSize {
		return nil, false
	}
	raw, err := os.ReadFile(path)
	return raw, err == nil
}

func readMarkerFile(path string) (marker, bool) {
	raw, ok := readSmallFile(path)
	if !ok {
		return marker{}, false
	}
	var value marker
	if appfiles.DecodeStrictJSON(raw, &value) != nil {
		return marker{}, false
	}
	value.Reason = value.Reason.fixed()
	return value, true
}

func readMarker(dir, id string) (marker, bool) {
	value, ok := readMarkerFile(filepath.Join(dir, markerName(id)))
	if !ok || value.StartID != id {
		return marker{}, false
	}
	return value, true
}

func encodePendingInstall(startID string) ([]byte, error) {
	if !validStartID(startID) {
		return nil, errors.New("invalid start identifier")
	}
	raw, err := json.Marshal(pendingInstall{StartID: startID})
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func writePendingInstall(dir, startID string) error {
	raw, err := encodePendingInstall(startID)
	if err != nil {
		return err
	}
	return appfiles.WritePrivateFile(filepath.Join(dir, pendingInstallName), raw)
}

func pendingInstallState(dir string) (present bool, startID string, err error) {
	path := filepath.Join(dir, pendingInstallName)
	present, err = pathPresent(path)
	if err != nil || !present {
		return present, "", err
	}
	raw, ok := readSmallFile(path)
	var value pendingInstall
	if !ok || appfiles.DecodeStrictJSON(raw, &value) != nil || !validStartID(value.StartID) {
		return true, "", nil
	}
	return true, value.StartID, nil
}

func clearStartFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == startRequestName || strings.HasPrefix(name, markerPrefix) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func claimStartRequest(dir, runID string) string {
	claim := filepath.Join(dir, startClaimPrefix+runID)
	if err := os.Rename(filepath.Join(dir, startRequestName), claim); err != nil {
		return ""
	}
	defer os.Remove(claim)
	raw, ok := readSmallFile(claim)
	if !ok {
		return ""
	}
	id := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if !validStartID(id) {
		return ""
	}
	return id
}

type Run struct {
	dir            string
	startID        string
	runID          string
	installPending bool
	pendingStartID string
	environment    Environment
	now            func() time.Time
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
	runID, err := NewStartID()
	if err != nil {
		return nil, fmt.Errorf("service %q: create a process identity: %w", name, err)
	}
	now := host.Now
	if now == nil {
		now = time.Now
	}
	run := &Run{dir: dir, runID: runID, environment: environment, now: now}
	run.startID = claimStartRequest(dir, runID)
	run.installPending, run.pendingStartID, err = pendingInstallState(dir)
	if err != nil {
		run.installPending, run.pendingStartID = true, ""
	}
	return run, nil
}

func (run *Run) Environment() Environment {
	return run.environment
}

func (run *Run) MayServe() bool {
	return !run.installPending || run.startID != "" && run.startID == run.pendingStartID
}

func (run *Run) Report(phase Phase, reason Reason) {
	value := marker{RunID: run.runID, Phase: phase, PID: os.Getpid(), Reason: reason.fixed(), UpdatedAt: run.now().UTC()}
	_ = appfiles.WritePrivateJSON(filepath.Join(run.dir, statusFileName), value)
	if run.startID != "" {
		value.StartID = run.startID
		_ = writeMarker(run.dir, run.startID, value)
	}
}
