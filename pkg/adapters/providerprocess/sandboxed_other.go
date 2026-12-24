//go:build !darwin && !linux

package providerprocess

import "context"

func TerminateSandboxed(context.Context, SandboxScope) (int, error) {
	return 0, ErrSandboxCheckUnavailable
}

func SandboxRecognized(SandboxScope) (bool, error) { return false, ErrSandboxCheckUnavailable }
