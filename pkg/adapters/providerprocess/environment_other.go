//go:build !darwin

package providerprocess

func HideEnvironment() error { return nil }
