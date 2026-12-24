package providerprocess

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	environmentFixture = "OPENLINKER_ENVIRONMENT_FIXTURE"
	fixtureSecret      = "synthetic-secret-51c7"
)

func TestEnvironmentFixtureProcess(t *testing.T) {
	mode := os.Getenv(environmentFixture)
	if mode == "" {
		return
	}
	if mode == "hide" {
		if err := HideEnvironment(); err != nil {
			fmt.Println("failed", err)
			os.Exit(3)
		}
	}
	child, err := exec.Command("/usr/bin/env").Output()
	fmt.Println("ready", os.Getenv("FIXTURE_SECRET") == fixtureSecret, strings.Contains(string(child), "FIXTURE_SECRET="+fixtureSecret), err)
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func startEnvironmentFixture(t *testing.T, mode string) int {
	t.Helper()
	input, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	output, report, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	process, err := os.StartProcess(os.Args[0], []string{os.Args[0], "-test.run=^TestEnvironmentFixtureProcess$"}, &os.ProcAttr{
		Files: []*os.File{input, report, os.Stderr},
		Env: []string{
			environmentFixture + "=" + mode, "FIXTURE_SECRET=" + fixtureSecret, "FIXTURE_SECRET=" + fixtureSecret, "malformed-" + fixtureSecret, "EMPTY=",
			"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "LC_ALL=C", "LAST_SECRET=" + fixtureSecret,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = input.Close()
	_ = report.Close()
	t.Cleanup(func() {
		_ = hold.Close()
		_ = process.Kill()
		_, _ = process.Wait()
		_ = output.Close()
	})
	_ = output.SetReadDeadline(time.Now().Add(20 * time.Second))
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil || line != "ready true true <nil>\n" {
		t.Fatalf("the process or its children lost the environment: %q %v", line, err)
	}
	return process.Pid
}

func TestHiddenEnvironmentStaysUsableButInvisibleToOtherPrograms(t *testing.T) {
	for mode, visible := range map[string]int{"keep": 4, "hide": 0} {
		t.Run(mode, func(t *testing.T) {
			seen, err := unix.SysctlRaw("kern.procargs2", startEnvironmentFixture(t, mode))
			if err != nil {
				t.Fatal(err)
			}
			if found := bytes.Count(seen, []byte(fixtureSecret)); found != visible {
				t.Fatalf("other programs see %d secrets, want %d", found, visible)
			}
			for _, harmless := range []string{"-test.run=^TestEnvironmentFixtureProcess$", "PATH=/usr/bin:/bin\x00", "LC_ALL=C\x00"} {
				if !bytes.Contains(seen, []byte(harmless)) {
					t.Fatalf("%q disappeared", harmless)
				}
			}
			if mode == "hide" && bytes.Contains(seen, []byte("FIXTURE_SECRET")) {
				t.Fatal("the name of a hidden variable is still visible")
			}
		})
	}
}
