package readonly

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

func nativeSandbox(ctx context.Context, exe, provider, dir, port string, args []string) (*exec.Cmd, error) {
	if runtime.GOOS == "linux" {
		return linuxInvocation(ctx, exe, provider, dir, port, args)
	}
	if runtime.GOOS != "darwin" || strings.ContainsAny(dir, "\x00\r\n\\\"") {
		return nil, errConfig
	}
	pinned := filepath.Join(filepath.Dir(dir), provider)
	cp := exec.CommandContext(ctx, "/bin/cp", "-c", exe, pinned)
	cp.Env = []string{"PATH=/usr/bin:/bin", "COPYFILE_DISABLE=1"}
	if cp.Run() != nil || os.Chmod(pinned, 0500) != nil {
		return nil, errConfig
	}
	if _, err := NativeVersion(provider, pinned); err != nil {
		return nil, errConfig
	}
	profile := darwinProfile(pinned, dir, port)
	command := []string{"-p", profile, pinned}
	return exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append(command, args...)...), nil
}

func darwinProfile(exe, dir, port string) string {
	var meta strings.Builder
	for parent := filepath.Dir(dir); parent != "/"; parent = filepath.Dir(parent) {
		for _, child := range []string{"", ".codex", ".git", "AGENTS.md", "AGENTS.override.md", ".codex/config.toml"} {
			fmt.Fprintf(&meta, "(literal %s) ", strconv.Quote(filepath.Join(parent, child)))
		}
	}
	return fmt.Sprintf(`(version 1)
(deny default)
(allow process-exec (literal %[1]s))
(allow file-read* (subpath %[2]s) (literal %[1]s) (subpath "/System") (subpath "/usr/lib") (subpath "/usr/share") (literal "/dev/null") (literal "/dev/urandom") (literal "/dev/random") (literal "/dev/tty") (literal "/"))
(allow file-read-metadata %[3]s (literal "/private/etc") (literal "/private/tmp") (literal "/private/var") (literal "/dev") (literal "/usr") (literal "/bin") (literal "/sbin") (literal "/Applications") (literal "/Library") (literal "/private") (literal "/etc") (literal "/tmp") (literal "/var"))
(allow file-write* (subpath %[2]s) (literal "/dev/null"))
(allow sysctl-read)
(allow user-preference-read (preference-domain "com.openai.codex") (preference-domain "com.openai.codex.enterprise") (preference-domain "com.apple.CoreFoundation"))
(allow file-read* (subpath "/Library/Managed Preferences") (subpath "/private/var/db/timezone") (literal "/private/etc/localtime") (literal "/private/etc/hosts") (literal "/dev/fd") (subpath "/dev/fd"))
(allow ipc-posix-shm-read-data)
(allow signal (target self))
(allow process-fork)
(allow process-info* (target self))
(allow mach-lookup (global-name "com.apple.system.logger") (global-name "com.apple.system.notification_center") (global-name "com.apple.system.opendirectoryd.libinfo") (global-name "com.apple.cfprefsd.daemon") (global-name "com.apple.cfprefsd.agent"))
(allow network-outbound (remote tcp "localhost:%[4]s"))
`, strconv.Quote(exe), strconv.Quote(dir), meta.String(), port)
}
