package providerprocess

import (
	"os"
	"time"
)

const startingPause = 500 * time.Millisecond

func StopAfterExit(client *os.ProcessState, stop func() error) error {
	if stop == nil {
		return nil
	}
	if err := stop(); err != nil || client != nil && client.Success() {
		return err
	}
	time.Sleep(startingPause)
	return stop()
}
