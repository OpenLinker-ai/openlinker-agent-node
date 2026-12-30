package readonly

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
)

const privatePort = "18110"

func nativeBridge(dir string) (net.Listener, string, error) {
	if runtime.GOOS != "linux" {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, "", errConfig
		}
		return l, l.Addr().String(), nil
	}
	folder, err := os.Open(filepath.Dir(dir))
	if err != nil {
		return nil, "", errConfig
	}
	defer folder.Close()
	socket := filepath.Join("/proc/self/fd", strconv.FormatUint(uint64(folder.Fd()), 10), "bridge")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, "", errConfig
	}
	l.SetUnlinkOnClose(false)
	if os.Chmod(filepath.Join(folder.Name(), "bridge"), 0600) != nil {
		l.Close()
		return nil, "", errConfig
	}
	return l, "127.0.0.1:" + privatePort, nil
}

func linuxInvocation(ctx context.Context, exe, provider, dir, port string, args []string) (*exec.Cmd, error) {
	if port != privatePort || provider != "codex" && provider != "claude" {
		return nil, errConfig
	}
	source, err := verifiedFile(exe, true)
	if err != nil {
		return nil, errConfig
	}
	defer source.Close()
	pinned := filepath.Join(filepath.Dir(dir), provider)
	copyFile, err := os.OpenFile(pinned, os.O_EXCL|os.O_WRONLY|os.O_CREATE, 0500)
	if err != nil {
		return nil, errConfig
	}
	size, copyErr := io.Copy(copyFile, io.LimitReader(source, (512<<20)+1))
	if copyFile.Close() != nil || copyErr != nil || size > 512<<20 || ctx.Err() != nil {
		return nil, errConfig
	}
	if _, err := NativeVersion(provider, pinned); err != nil {
		return nil, errConfig
	}
	return linuxCommand(ctx, pinned, provider, dir, port, args), nil
}

func linuxCommand(ctx context.Context, exe, provider, dir, port string, args []string) *exec.Cmd {
	engine := "/usr/bin/" + provider
	socket := filepath.Join(filepath.Dir(dir), "bridge")
	cmd := []string{
		"--unshare-user", "--unshare-all", "--die-with-parent", "--new-session", "--cap-drop", "ALL", "--disable-userns",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--dir", "/etc",
		"--ro-bind", "/usr/lib/aarch64-linux-gnu", "/usr/lib/aarch64-linux-gnu",
		"--symlink", "aarch64-linux-gnu/ld-linux-aarch64.so.1", "/usr/lib/ld-linux-aarch64.so.1",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/bin", "/bin",
		"--ro-bind", "/usr/bin/dash", "/usr/bin/sh", "--ro-bind", "/usr/bin/socat", "/usr/bin/socat",
		"--ro-bind", exe, engine, "--ro-bind", socket, "/bridge",
		"--bind", dir, "/isolated", "--chdir", "/isolated/work", "--hostname", "isolated",
		"--", "/bin/sh", "-c", `
/usr/bin/socat "TCP4-LISTEN:$1,bind=127.0.0.1,fork,reuseaddr,max-children=1" "UNIX-CONNECT:/bridge" </dev/null >/dev/null 2>&1 &
proxy=$!
shift
"$@"
result=$?
kill "$proxy" 2>/dev/null
wait "$proxy" 2>/dev/null
exit "$result"
`, "isolated", port, engine,
	}
	return exec.CommandContext(ctx, "/usr/bin/bwrap", append(cmd, args...)...)
}
