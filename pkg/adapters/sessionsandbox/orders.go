package sessionsandbox

import (
	"context"
	"errors"
	"path/filepath"
	"time"
)

const (
	lockRetryLimit = 500 * time.Millisecond
	lockRetryPause = 10 * time.Millisecond
)

var endingLimit = 30 * time.Second

func lockSession(ctx context.Context, root, name string) (ownedSession, error) {
	busy := errors.New("native session is busy or its ownership lock is unsafe")
	last := time.Now().Add(endingLimit)
	for deadline := time.Now().Add(lockRetryLimit); ; {
		control, err := privateDirectory(root, name)
		if err != nil && ownedDirectory(filepath.Join(root, name)) {
			return ownedSession{}, err
		}
		if err == nil {
			owned, refused := takeSession(control)
			if refused == nil {
				owned.order = &workingOrder{ctx}
				orders.Store(control, owned.order)
				return owned, nil
			}
			if !inUseOrGone(refused) {
				return ownedSession{}, busy
			}
			err = busy
			if orderIsEnding(control) {
				deadline = time.Now().Add(lockRetryLimit)
			}
		}
		if now := time.Now(); now.After(deadline) || now.After(last) {
			return ownedSession{}, err
		}
		select {
		case <-ctx.Done():
			return ownedSession{}, ctx.Err()
		case <-time.After(lockRetryPause):
		}
	}
}

func orderIsEnding(control string) bool {
	order, working := orders.Load(control)
	return working && order.(*workingOrder).Err() != nil
}
