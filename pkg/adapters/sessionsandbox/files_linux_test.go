package sessionsandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLargeFileIdentityTracksReplacementsWithinOneClockTick(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "one"), filepath.Join(root, "two")
	sample := func() fileIdentity {
		t.Helper()
		usage, err := measureDirectories(context.Background(), 4096, root)
		if err != nil || len(usage.large) != 1 {
			t.Fatalf("expected one large file, found %d, error %v", len(usage.large), err)
		}
		for id := range usage.large {
			return id
		}
		panic("unreachable")
	}
	writeBytes(t, first, 65536)
	initial := sample()
	if err := os.Link(first, second); err != nil {
		t.Fatal(err)
	}
	if sample() != initial {
		t.Fatal("hard links must keep the file identity")
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(second, first); err != nil {
		t.Fatal(err)
	}
	if sample() != initial {
		t.Fatal("renaming must keep the file identity")
	}
	previous := initial
	for range 32 {
		if err := os.Remove(first); err != nil {
			t.Fatal(err)
		}
		writeBytes(t, first, 65536)
		current := sample()
		if current == previous {
			t.Fatal("a replacement inherited the previous file identity")
		}
		previous = current
	}
}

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
