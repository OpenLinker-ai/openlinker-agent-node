//go:build darwin || linux

package providerprocess

import (
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestPhysicalMemoryMatchesTheSystemReport(t *testing.T) {
	got, err := PhysicalMemory()
	if err != nil {
		t.Fatal(err)
	}
	var want uint64
	if runtime.GOOS == "darwin" {
		raw, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output()
		if err != nil {
			t.Fatal(err)
		}
		want, err = strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		pages, err := exec.Command("getconf", "_PHYS_PAGES").Output()
		if err != nil {
			t.Fatal(err)
		}
		size, err := exec.Command("getconf", "PAGESIZE").Output()
		if err != nil {
			t.Fatal(err)
		}
		count, countErr := strconv.ParseUint(strings.TrimSpace(string(pages)), 10, 64)
		bytes, sizeErr := strconv.ParseUint(strings.TrimSpace(string(size)), 10, 64)
		if countErr != nil || sizeErr != nil {
			t.Fatal(countErr, sizeErr)
		}
		want = count * bytes
	}
	if got != want {
		t.Fatalf("physical memory %d, system reports %d", got, want)
	}
}
