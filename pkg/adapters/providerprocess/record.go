package providerprocess

import "errors"

var ErrProcessEnded = errors.New("the process has already ended")

type ProcessRecord struct {
	PID   int    `json:"pid"`
	Birth uint64 `json:"birth"`
	Boot  string `json:"boot,omitempty"`
}
