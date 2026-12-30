package readonly

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func nativeReadControl(t *testing.T) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(base, "isolated")
	private := filepath.Join(base, "original")
	if os.Mkdir(shared, 0700) != nil || os.Mkdir(filepath.Join(shared, "work"), 0700) != nil ||
		os.WriteFile(private, []byte("other"), 0600) != nil ||
		os.WriteFile(filepath.Join(shared, "allowed"), []byte("available"), 0600) != nil {
		t.Fatal("missing boundary files")
	}
	bridge, addr, err := nativeBridge(shared)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" || runtime.GOOS == "linux" && bridge.Addr().Network() != "unix" {
		t.Fatal("unexpected bridge boundary")
	}
	for _, allow := range []bool{true, false} {
		target := private
		if allow {
			target = filepath.Join(shared, "allowed")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		var cmd *exec.Cmd
		switch runtime.GOOS {
		case "darwin":
			cmd = exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", darwinProfile("/bin/cat", shared, port), "/bin/cat", target)
		case "linux":
			if allow {
				target = "/isolated/allowed"
			}
			cmd = linuxCommand(ctx, "/usr/bin/cat", "codex", shared, port, []string{target})
		default:
			cancel()
			t.Fatal("unsupported isolation platform")
		}
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
		cmd.Dir = filepath.Join(shared, "work")
		out, err := cmd.Output()
		cancel()
		if allow && (err != nil || !bytes.Equal(out, []byte("available"))) || !allow && (err == nil || len(out) != 0) {
			t.Fatalf("host file boundary did not hold for public=%t: %v", allow, err)
		}
	}
}
