//go:build !darwin && !linux

package providerprocess

func NewMeter(SandboxScope) (*Meter, error) {
	return nil, ErrUsageUnavailable
}
