package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

const hostAuthWaitTextEvent = `run.message.delta {"text":"Waiting for another Node client using this provider to finish (host-auth serial policy)."}`

func contendedHostAuthEvents(t *testing.T, c ProviderConfig) (events []string, lockPath string) {
	t.Helper()
	c.sandbox = &sessionsandbox.Session{}
	path, err := hostAuthLockPath(c)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := appfiles.AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	defer lock.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err = acquireHostAuthPermit(ctx, c, func(eventType string, payload any) error {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		events = append(events, eventType+" "+string(raw))
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended wait = %v", err)
	}
	return events, path
}

func TestHostAuthWaitDefaultEventStreamIsUnchanged(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		events, _ := contendedHostAuthEvents(t, isolationConfig(t, provider))
		if len(events) != 1 || events[0] != hostAuthWaitTextEvent {
			t.Fatalf("%s default wait events = %q", provider, events)
		}
	}
}
