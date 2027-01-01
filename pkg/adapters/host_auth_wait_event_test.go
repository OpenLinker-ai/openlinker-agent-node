package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

func TestHostAuthWaitStatusEventIsAddedOnlyWhenEnabled(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		c := isolationConfig(t, provider)
		home := ""
		for _, entry := range c.Env {
			if value, ok := strings.CutPrefix(entry, "HOME="); ok {
				home = value
			}
		}
		c.HostAuthWaitStatusEvent = true
		events, lockPath := contendedHostAuthEvents(t, c)
		want := `run.status.changed {"phase":"provider_waiting_host_lock","provider":"` + provider + `","status":"provider_waiting_host_lock"}`
		if len(events) != 2 || events[0] != hostAuthWaitTextEvent || events[1] != want {
			t.Fatalf("%s enabled wait events = %q", provider, events)
		}
		if HostAuthWaitPhase != "provider_waiting_host_lock" {
			t.Fatalf("phase name = %s", HostAuthWaitPhase)
		}
		forbidden := []string{home, lockPath, filepath.Dir(lockPath), filepath.Base(lockPath), "principal-1", "agent-1"}
		if current, err := user.Current(); err == nil && len(current.Username) > 2 {
			forbidden = append(forbidden, current.Username)
		}
		for _, value := range forbidden {
			if value != "" && strings.Contains(events[1], value) {
				t.Fatalf("the status event carries a path or identity (%q): %s", value, events[1])
			}
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(events[1], "run.status.changed ")), &payload); err != nil || len(payload) != 3 {
			t.Fatalf("status event fields = %v %v", payload, err)
		}
	}
}

func TestHostAuthWaitStatusEventFailureStopsTheWait(t *testing.T) {
	c := isolationConfig(t, "codex")
	c.sandbox = &sessionsandbox.Session{}
	c.HostAuthWaitStatusEvent = true
	path, err := hostAuthLockPath(c)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := appfiles.AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	emitErr := errors.New("fixture event transport closed")
	var seen []string
	_, err = acquireHostAuthPermit(context.Background(), c, func(eventType string, _ any) error {
		seen = append(seen, eventType)
		if eventType == "run.status.changed" {
			return emitErr
		}
		return nil
	})
	if !errors.Is(err, emitErr) || strings.Join(seen, ",") != "run.message.delta,run.status.changed" {
		t.Fatalf("status event failure = %v after %v", err, seen)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := acquireHostAuthPermit(ctx, c, nil)
	if err != nil {
		t.Fatal("a failed wait leaked admission:", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestHostAuthWaitStatusEventIsSilentWithoutContention(t *testing.T) {
	for _, concurrency := range []string{"", "serial", "client-managed"} {
		c := isolationConfig(t, "claude")
		c.sandbox = &sessionsandbox.Session{}
		c.HostAuthWaitStatusEvent = true
		c.HostAuthConcurrency = concurrency
		path, err := hostAuthLockPath(c)
		if err != nil {
			t.Fatal(err)
		}
		var events int
		emit := func(string, any) error { events++; return nil }
		if concurrency == "client-managed" {
			lock, err := appfiles.AcquireLock(path)
			if err != nil {
				t.Fatal(err)
			}
			release, err := acquireHostAuthPermit(context.Background(), c, emit)
			if err != nil || events != 0 {
				t.Fatalf("client-managed admission waited or emitted: %v %d", err, events)
			}
			_ = release()
			_ = lock.Release()
		} else {
			release, err := acquireHostAuthPermit(context.Background(), c, emit)
			if err != nil || events != 0 {
				t.Fatalf("uncontended admission emitted %d events: %v", events, err)
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.Remove(path)
	}
}
