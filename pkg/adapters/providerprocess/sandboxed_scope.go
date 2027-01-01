//go:build darwin || linux

package providerprocess

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

func (scope SandboxScope) unchanged() error {
	if !filepath.IsAbs(scope.Writable) || !filepath.IsAbs(scope.Hidden) {
		return errors.New("session sandbox scope requires absolute paths")
	}
	workspace, err := os.Lstat(scope.Writable)
	if err == nil && !workspace.IsDir() || err != nil && !errors.Is(err, fs.ErrPermission) {
		return errors.New("session sandbox scope requires a workspace directory")
	}
	if !scope.Lock.Current(scope.Hidden) {
		return errors.New("the lock of the session is not held, or another session took its place")
	}
	return nil
}
