//go:build !darwin && !linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServiceCommandIsUnsupportedOnThisPlatform(t *testing.T) {
	binary := buildTransportFixture(t, "agent-node", ".")
	envFile := filepath.Join(t.TempDir(), "node.env")
	if err := os.WriteFile(envFile, []byte("OPENLINKER_AGENT_NODE_DATA_DIR="+filepath.Join(t.TempDir(), "runtime")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"service", "install", "--name", "alpha", "--env-file", envFile},
		{"service", "run", "--name", "alpha"},
		{"service", "status"},
		{"service", "status", "--name", "alpha", "--json"},
		{"service", "restart", "--name", "alpha"},
		{"service", "uninstall", "--name", "alpha", "--purge-env"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			home := t.TempDir()
			env := []string{
				"HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + filepath.Join(home, "AppData", "Roaming"),
				"LOCALAPPDATA=" + filepath.Join(home, "AppData", "Local"), "SystemRoot=" + os.Getenv("SystemRoot"),
				"PATH=" + os.Getenv("PATH"),
			}
			stdout, stderr, err := runServiceBinary(t, binary, env, 10*time.Second, args...)
			if err == nil || stdout != "" || !strings.Contains(stderr, "not supported") {
				t.Fatalf("service on an unsupported platform: error=%v stdout=%q stderr=%q", err, stdout, stderr)
			}
			entries, err := os.ReadDir(home)
			if err != nil || len(entries) != 0 {
				t.Fatalf("an unsupported service command wrote under the home directory: %v %v", entries, err)
			}
		})
	}
}
