package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestInvitedCallersConfigBeforeStartup(t *testing.T) {
	binary := buildTransportFixture(t, "agent-node", ".")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	for _, tc := range []struct {
		mode, value, mock string
		ok                bool
	}{
		{"http", "", "", true}, {"command", "true", "", true}, {"a2a", "true", "", true},
		{"http", "secret-typo", "", false}, {"claude", "true", "", false}, {"codex", "true", "", false}, {"codex", "true", "secret-mock", false},
	} {
		t.Run(tc.mode+"/"+tc.value, func(t *testing.T) {
			dir := t.TempDir()
			env := append(transportEnv(t),
				"OPENLINKER_URL="+server.URL, "OPENLINKER_AGENT_ID=22222222-2222-4222-8222-222222222222",
				"OPENLINKER_AGENT_TOKEN=synthetic-secret", "OPENLINKER_AGENT_NODE_DATA_DIR="+filepath.Join(dir, "state"),
				"OPENLINKER_AGENT_NODE_ACCEPT_INVITED_CALLERS="+tc.value, "OPENLINKER_AGENT_NODE_ADAPTER="+tc.mode,
				"OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off", "OPENLINKER_AGENT_NODE_CODEX_MOCK_RESPONSE="+tc.mock,
				"OPENLINKER_AGENT_NODE_CODEX_BIN="+filepath.Join(dir, "missing-codex"), "OPENLINKER_AGENT_NODE_CLAUDE_BIN="+filepath.Join(dir, "missing-claude"))
			for _, args := range [][]string{{"--check-config"}, nil} {
				if tc.ok && len(args) == 0 {
					continue
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				cmd := exec.CommandContext(ctx, binary, args...)
				cmd.Dir, cmd.Env = dir, env
				raw, err := cmd.CombinedOutput()
				cancel()
				for _, private := range []string{dir, server.URL, "secret-typo", "secret-mock", "synthetic-secret"} {
					if strings.Contains(string(raw), private) {
						t.Fatalf("private configuration in diagnostics for %v", args)
					}
				}
				if tc.ok {
					var report struct {
						Accept *bool `json:"accept_invited_callers"`
					}
					if err != nil || json.Unmarshal(raw, &report) != nil || report.Accept == nil || *report.Accept != (tc.value == "true") {
						t.Fatalf("missing or incorrect switch in configuration report: %v %s", err, raw)
					}
				} else if err == nil || !strings.Contains(string(raw), "OPENLINKER_AGENT_NODE_ACCEPT_INVITED_CALLERS") {
					t.Fatalf("expected an early configuration error for %v: %v %s", args, err, raw)
				}
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 || requests.Load() != 0 {
					t.Fatal("configuration started discovery or wrote state")
				}
			}
		})
	}
}
