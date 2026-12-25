//go:build !darwin && !linux

package sandboxprobe

import "time"

type Pipe struct{}

func OpenPipe(string) *Pipe { return nil }

func (*Pipe) Held(time.Duration) bool { return false }

func (*Pipe) Close() {}
