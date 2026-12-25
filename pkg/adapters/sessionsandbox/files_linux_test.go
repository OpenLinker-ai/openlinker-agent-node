package sessionsandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestADiskThatTakesNoMoreFilesIsFull(t *testing.T) {
	const (
		fullDisk = "OPENLINKER_TEST_FULL_DISK"
		refused  = 77
		fill     = `mount -t tmpfs -o nr_inodes=64,size=64m none "$1" || exit 77
number=0
while (: > "$1/$number") 2>/dev/null; do number=$((number + 1)); done
exec "$2" -test.v -test.run "$3"`
	)
	if disk := os.Getenv(fullDisk); disk != "" {
		free, err := smallestFreeSpace(disk)
		fmt.Println("measured", free, err)
		return
	}
	disk := t.TempDir()
	command := exec.Command("unshare", "--user", "--map-root-user", "--mount", "/bin/sh", "-c", fill, "sh", disk, os.Args[0], "^"+t.Name()+"$")
	command.Env = append(os.Environ(), fullDisk+"="+disk)
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if errors.Is(err, exec.ErrNotFound) || errors.As(err, &exit) && (exit.ExitCode() == refused || strings.Contains(string(output), "unshare: ")) {
		t.Skipf("this system lets nobody but root mount a file system: %v %s", err, output)
	}
	if err != nil || !strings.Contains(string(output), "measured 0 <nil>") {
		t.Fatalf("a disk without room for a new file has free space: %v %s", err, output)
	}
}
