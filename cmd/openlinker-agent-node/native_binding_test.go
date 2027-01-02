package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNextNodeNativeBindingCommand(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "node.exe")
	state := filepath.Join(dir, "worker")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", binary, ".").Run(); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--native-binding"}, {"--native-binding", "--version"}, {"--version", "--native-binding"}, {"--native-binding", "--native-binding"}, {"--native-binding=private-value"}, {"--native-binding", "private-value"}} {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "OPENLINKER_AGENT_NODE_DATA_DIR=" + state, "OPENLINKER_AGENT_NODE_ADAPTER=codex", "OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off", "OPENLINKER_AGENT_NODE_CODEX_BIN=" + binary}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err == nil || len(out) != 0 || !strings.Contains(stderr.String(), "native binding unavailable") || strings.Contains(stderr.String(), "private-value") {
			t.Error("expected unconditional, redacted native binding rejection")
		}
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Error("offline binding touched worker state")
	}
}
