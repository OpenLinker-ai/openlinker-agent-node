package servicehost

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	EnvFileName         = "service.env"
	SerialAdmissionNote = "Instances that share one provider login directory run one Run at a time by default (host-auth serial admission)."

	DefaultStartTimeout = 30 * time.Second
	DefaultStopTimeout  = 25 * time.Second
	DefaultPollInterval = 100 * time.Millisecond

	stopConfirmMargin = 5 * time.Second
	productDirectory  = "openlinker-agent-node"
	servicesDirectory = "services"
	maximumNameLength = 32
)

var (
	ErrUnsupported        = errors.New("the service command is not supported on this platform")
	ErrInvalidName        = errors.New("invalid service name")
	ErrNotInstalled       = errors.New("service is not installed")
	ErrAlreadyInstalled   = errors.New("service is already installed")
	ErrDataDirNotAbsolute = errors.New("the data directory must be an absolute path")
	ErrDataDirConflict    = errors.New("the data directory belongs to another installed service")
	ErrStartFailed        = errors.New("the service did not start")
	ErrRollbackIncomplete = errors.New("the failed install could not be rolled back")
	ErrStopUnconfirmed    = errors.New("the service manager did not confirm that the service stopped")
)

type Settings struct {
	DataDir    string
	Executable string
}

type Host struct {
	ConfigDir  string
	HomeDir    string
	Executable string
	Manager    Manager
	Validate   func(Environment) (Settings, error)
	DataDirKey string

	Now          func() time.Time
	Sleep        func(time.Duration)
	ProcessAlive func(pid int) bool
	NewStartID   func() (string, error)

	StartTimeout time.Duration
	StopTimeout  time.Duration
	PollInterval time.Duration
}

func New() (*Host, error) {
	host := &Host{
		Now:          time.Now,
		Sleep:        time.Sleep,
		ProcessAlive: ProcessAlive,
		NewStartID:   NewStartID,
		StartTimeout: DefaultStartTimeout,
		StopTimeout:  DefaultStopTimeout,
		PollInterval: DefaultPollInterval,
	}
	if err := configurePlatform(host); err != nil {
		return nil, err
	}
	return host, nil
}

func NewStartID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func ValidateName(name string) error {
	valid := len(name) > 0 && len(name) <= maximumNameLength
	for index := 0; valid && index < len(name); index++ {
		character := name[index]
		letterOrDigit := character >= 'a' && character <= 'z' || character >= '0' && character <= '9'
		valid = letterOrDigit || character == '-' && index > 0 && index < len(name)-1
	}
	if !valid {
		return fmt.Errorf("%w: use 1 to %d lowercase letters, digits or hyphens, starting and ending with a letter or digit", ErrInvalidName, maximumNameLength)
	}
	return nil
}

func RequireAbsoluteDataDir(variable, dataDir string) error {
	if !filepath.IsAbs(dataDir) {
		return fmt.Errorf("%w: set %s to an absolute path for a service", ErrDataDirNotAbsolute, variable)
	}
	return nil
}

func (host *Host) supported() error {
	if host == nil || host.Manager == nil {
		return ErrUnsupported
	}
	return nil
}

func (host *Host) servicesRoot() string {
	return filepath.Join(host.ConfigDir, productDirectory, servicesDirectory)
}

func (host *Host) ServiceDir(name string) string {
	return filepath.Join(host.servicesRoot(), name)
}

func (host *Host) EnvPath(name string) string {
	return filepath.Join(host.ServiceDir(name), EnvFileName)
}

func (host *Host) instanceNames() ([]string, error) {
	entries, err := os.ReadDir(host.servicesRoot())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && ValidateName(entry.Name()) == nil {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func (host *Host) stopAndRemove(ctx context.Context, name string) error {
	if err := host.Manager.Stop(ctx, name); err != nil {
		return fmt.Errorf("%w: %v", ErrStopUnconfirmed, err)
	}
	deadline := host.Now().Add(host.StopTimeout + stopConfirmMargin)
	for {
		state, err := host.Manager.State(ctx, name)
		if err == nil && !state.Active {
			break
		}
		if !host.Now().Before(deadline) {
			if err != nil {
				return fmt.Errorf("%w: %v", ErrStopUnconfirmed, err)
			}
			return fmt.Errorf("%w: it is still %s", ErrStopUnconfirmed, state.Detail)
		}
		host.Sleep(host.PollInterval)
	}
	if err := os.Remove(host.Manager.UnitPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return host.Manager.Removed(ctx, name)
}
