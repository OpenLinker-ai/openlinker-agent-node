package servicehost

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
)

const (
	EnvFileName         = "service.env"
	SerialAdmissionNote = "Instances that share one provider login directory run one Run at a time by default (host-auth serial admission)."

	DefaultStartTimeout = 30 * time.Second
	DefaultStopTimeout  = 25 * time.Second
	DefaultPollInterval = 100 * time.Millisecond

	stopConfirmMargin  = 5 * time.Second
	productDirectory   = "openlinker-agent-node"
	servicesDirectory  = "services"
	managementLockName = ".lock"
	maximumNameLength  = 32
)

var (
	ErrUnsupported        = errors.New("the service command is not supported on this platform")
	ErrInvalidName        = errors.New("invalid service name")
	ErrNotInstalled       = errors.New("service is not installed")
	ErrAlreadyInstalled   = errors.New("service is already installed")
	ErrInstallIncomplete  = errors.New("an earlier install of this service did not finish")
	ErrBusy               = errors.New("another service install, restart or uninstall is in progress")
	ErrUnsafePath         = errors.New("unsafe service path")
	ErrDataDirNotAbsolute = errors.New("the data directory must be an absolute path")
	ErrDataDirConflict    = errors.New("the data directory belongs to another installed service")
	ErrStartFailed        = errors.New("the service did not start")
	ErrRollbackIncomplete = errors.New("the failed install could not be rolled back")
	ErrStopUnconfirmed    = errors.New("the service manager did not confirm that the service stopped")
)

type Settings struct {
	DataDir           string
	Executable        string
	ExecutableSetting string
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

	writeFile func(path string, raw []byte) error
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

func (host *Host) BaseEnvironment() map[string]string {
	base := map[string]string{"HOME": host.HomeDir}
	if host.Manager != nil {
		base["PATH"] = host.Manager.DefaultPath()
	}
	if runtime.GOOS == "linux" {
		base["XDG_CONFIG_HOME"] = host.ConfigDir
	}
	return base
}

func (host *Host) write(path string, raw []byte) error {
	if host.writeFile != nil {
		return host.writeFile(path, raw)
	}
	return appfiles.WritePrivateFile(path, raw)
}

func (host *Host) productRoot() string {
	return filepath.Join(host.ConfigDir, productDirectory)
}

func ServicesRoot(configDir string) string {
	return filepath.Join(configDir, productDirectory, servicesDirectory)
}

func (host *Host) servicesRoot() string {
	return ServicesRoot(host.ConfigDir)
}

func (host *Host) ServiceDir(name string) string {
	return filepath.Join(host.servicesRoot(), name)
}

func (host *Host) EnvPath(name string) string {
	return filepath.Join(host.ServiceDir(name), EnvFileName)
}

func pathPresent(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	return true, nil
}

func privateDirectoryPresent(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, fmt.Errorf("%w: %s is not a plain directory", ErrUnsafePath, path)
	}
	if !providersession.OwnedByCurrentUser(info) {
		return false, fmt.Errorf("%w: %s is not owned by the current user", ErrUnsafePath, path)
	}
	return true, nil
}

func ensurePrivateDirectory(path string) error {
	present, err := privateDirectoryPresent(path)
	if err != nil || present {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	present, err = privateDirectoryPresent(path)
	if err == nil && !present {
		err = fmt.Errorf("%w: %s disappeared while it was created", ErrUnsafePath, path)
	}
	return err
}

func (host *Host) ensureServicesRoot() error {
	if err := os.MkdirAll(host.ConfigDir, 0o700); err != nil {
		return err
	}
	if err := ensurePrivateDirectory(host.productRoot()); err != nil {
		return err
	}
	return ensurePrivateDirectory(host.servicesRoot())
}

func (host *Host) serviceDirPresent(name string) (bool, error) {
	for _, parent := range []string{host.productRoot(), host.servicesRoot()} {
		present, err := privateDirectoryPresent(parent)
		if err != nil || !present {
			return false, err
		}
	}
	present, err := privateDirectoryPresent(host.ServiceDir(name))
	if err != nil {
		return false, fmt.Errorf("service %q: %w", name, err)
	}
	return present, nil
}

func (host *Host) lockManagement() (func(), error) {
	if err := host.ensureServicesRoot(); err != nil {
		return nil, err
	}
	lock, err := appfiles.AcquireLock(filepath.Join(host.servicesRoot(), managementLockName))
	if errors.Is(err, appfiles.ErrLockBusy) {
		return nil, ErrBusy
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the service management lock is not usable", ErrUnsafePath)
	}
	return func() { _ = lock.Release() }, nil
}

func (host *Host) instanceNames() ([]string, error) {
	for _, parent := range []string{host.productRoot(), host.servicesRoot()} {
		present, err := privateDirectoryPresent(parent)
		if err != nil {
			return nil, err
		}
		if !present {
			return nil, nil
		}
	}
	entries, err := os.ReadDir(host.servicesRoot())
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if ValidateName(entry.Name()) != nil {
			continue
		}
		if _, err := host.serviceDirPresent(entry.Name()); err != nil {
			return nil, err
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

func (host *Host) stopAndRemove(ctx context.Context, name string) error {
	if err := host.Manager.Stop(ctx, name); err != nil {
		return fmt.Errorf("%w: %v", ErrStopUnconfirmed, err)
	}
	deadline := host.Now().Add(host.StopTimeout + stopConfirmMargin)
	for {
		state, err := host.Manager.State(ctx, name)
		if err == nil && state.Job == JobStopped {
			break
		}
		if !host.Now().Before(deadline) {
			if err != nil {
				return fmt.Errorf("%w: %v", ErrStopUnconfirmed, err)
			}
			return fmt.Errorf("%w: it is still %s", ErrStopUnconfirmed, state.description())
		}
		host.Sleep(host.PollInterval)
	}
	if err := os.Remove(host.Manager.UnitPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return host.Manager.Removed(ctx, name)
}
