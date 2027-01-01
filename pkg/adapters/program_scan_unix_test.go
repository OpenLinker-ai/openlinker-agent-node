//go:build darwin || linux

package adapters

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProgramScanFixtureProcess(t *testing.T) {
	if os.Getenv("OPENLINKER_PROGRAM_SCAN_FIXTURE") == "" {
		return
	}
	_ = os.WriteFile(os.Getenv("OPENLINKER_PROGRAM_SCAN_READY"), nil, 0o600)
	_, _ = io.Copy(io.Discard, os.NewFile(3, "held"))
}

func TestTheProgramScanReadsOnlyProgramsOfThisTest(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	secret, directory := syntheticSecret("scan"), t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "key-pattern"), []byte(strings.TrimPrefix(secret, "synthetic-")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hold := func(launch string, outside bool) {
		t.Helper()
		ready := filepath.Join(t.TempDir(), "ready")
		command := exec.Command("/bin/sh", "-c", launch, executable, "-test.run=^TestProgramScanFixtureProcess$")
		command.Env = append(os.Environ(), "OPENLINKER_PROGRAM_SCAN_FIXTURE="+secret, "OPENLINKER_PROGRAM_SCAN_READY="+ready)
		held, release, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		command.ExtraFiles = []*os.File{held}
		t.Cleanup(func() { _ = errors.Join(release.Close(), command.Wait()) })
		if err := errors.Join(command.Start(), held.Close()); err != nil {
			t.Fatal(err)
		}
		if outside {
			_ = command.Wait()
		}
		for deadline := time.Now().Add(20 * time.Second); !fileExists(ready); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the program did not start")
			}
		}
	}
	scan := func() []string {
		t.Helper()
		command := exec.Command("/bin/bash", "-c", programScan())
		command.Dir = directory
		output, err := command.CombinedOutput()
		report := programScanReport.FindStringSubmatch(string(output))
		if err != nil || report == nil || report[1] == "0" {
			t.Fatalf("the scan did not work: %v %s", err, output)
		}
		return report
	}
	hold(`"$0" "$1" >/dev/null 2>&1 &`, true)
	if report := scan(); report[2] != "0" {
		t.Fatalf("the scan read a program outside of this test: %v", report)
	}
	hold(`exec "$0" "$1" >/dev/null 2>&1`, false)
	if report := scan(); report[2] != "1" {
		t.Fatalf("the scan did not find the key in the environment of a program of this test: %v", report)
	}
}
