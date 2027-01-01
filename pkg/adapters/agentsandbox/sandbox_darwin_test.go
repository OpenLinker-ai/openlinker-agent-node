package agentsandbox

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func probeSystem(action string, arguments []string) int {
	if action != "inspect" {
		return 2
	}
	pid, _ := strconv.Atoi(arguments[0])
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	fmt.Println(string(bytes.ReplaceAll(raw, []byte{0}, []byte("\n"))), err)
	return 0
}

func TestProcessArgumentsAreReadableOnlyOutsideTheSandbox(t *testing.T) {
	t.Parallel()
	bystander := startBystander(t, "BYSTANDER=secret-in-an-environment")
	raw, err := unix.SysctlRaw("kern.procargs2", bystander.Process.Pid)
	if err != nil || !strings.Contains(string(raw), "secret-in-an-environment") {
		t.Fatal("the inspection used by the sandbox tests does not work at all")
	}
}

func TestMoreTrustedProgramsCannotBeStarted(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	output := w.shell(`for program in /bin/ps /usr/bin/crontab /usr/bin/at; do
[ -u "$program" ] || continue
"$program" -l </dev/null >/dev/null 2>message; status=$?
echo "$(basename "$program") $status $(grep -c 'not permitted' message)"
done`)
	if !strings.Contains(output, "ps 126 1\n") || !strings.Contains(output, "crontab 126 1\n") {
		t.Fatal(output)
	}
	for line := range strings.Lines(output) {
		if !strings.HasSuffix(line, " 126 1\n") {
			t.Errorf("a set-user-ID program was started: %s", line)
		}
	}
}

func TestProgramsBuiltForIntelStart(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	script := "/usr/bin/arch -x86_64 /usr/bin/uname -m 2>&1"
	if w.outside(script) != "x86_64\n" {
		t.Skip("this computer cannot run programs built for Intel")
	}
	if output := w.shell(script); output != "x86_64\n" {
		t.Fatalf("a program built for Intel did not start: %q", output)
	}
}

func TestSystemServicesCannotRunJobsForTheAgent(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	label := fmt.Sprintf("ai.openlinker.test.%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = exec.Command("launchctl", "remove", label).Run() })
	escaped := filepath.Join(w.other, "escaped")
	w.shell(`launchctl submit -l ` + label + ` -- /usr/bin/touch '` + escaped + `'
/usr/bin/osascript -e 'do shell script "/usr/bin/touch ` + escaped + `"'`)
	time.Sleep(500 * time.Millisecond)
	if err := exec.Command("launchctl", "list", label).Run(); err == nil {
		t.Fatal("the agent could submit a job to launchd")
	}
	if matches, _ := filepath.Glob(filepath.Join(w.other, "*")); len(matches) != 0 {
		t.Fatalf("the agent worked outside its sandbox: %v", matches)
	}
}

func TestPreferencesOfTheSellerStayPrivate(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	if control := w.outside("defaults read -g 2>/dev/null"); control == "" {
		t.Skip("this account has no global preferences to protect")
	}
	if output := w.shell("defaults read -g 2>/dev/null"); output != "" {
		t.Fatalf("the preferences of this account were readable: %d bytes", len(output))
	}
}

func TestTheIdentityOfTheComputerStaysPrivate(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	script := "/usr/sbin/ioreg -rd1 -c IOPlatformExpertDevice | grep -c IOPlatformSerialNumber; /usr/sbin/nvram -p 2>/dev/null | wc -l | tr -d ' '"
	if control := w.outside(script); control == "0\n0\n" {
		t.Fatal("this computer shows no identity even without a sandbox")
	}
	if output := w.shell(script); output != "0\n0\n" {
		t.Fatalf("the sandbox shows hardware details: %q", output)
	}
}

func TestAPolicyIsOnlyWrittenIntoTheFilePreparedForIt(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	w.write(w.sandbox.PolicyPath, strings.Repeat("an earlier policy ", 4096))
	if _, _, err := w.sandbox.launch(t.Context(), "", []string{"/usr/bin/true"}); err != nil || w.read(w.sandbox.PolicyPath) != w.sandbox.profile() {
		t.Fatalf("the policy was not replaced: %v", err)
	}
	if err := os.Remove(w.sandbox.PolicyPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.sandbox.launch(t.Context(), "", []string{"/usr/bin/true"}); err == nil {
		t.Error("a program would start although nobody prepared a policy file")
	}
	if found, err := os.ReadDir(w.control); err != nil || len(found) != 0 {
		t.Errorf("a file was created in a directory that belongs to somebody else: %v %v", found, err)
	}
}

func TestTheProfileGrantsNothingBroad(t *testing.T) {
	t.Parallel()
	w := newWorkshop(t)
	w.serveModel()
	w.shell("true")
	profile := w.read(w.sandbox.PolicyPath)
	for _, forbidden := range []string{
		"(allow default)", "(allow file-read*)", "(allow file-read-metadata)", "(allow mach-lookup)", "(allow sysctl-read)", "(allow process-exec)", "(allow process-info*)", "(allow signal)",
		`(subpath "/")`, `(subpath "/Users")`, `(subpath "/private")`, `(subpath "/private/tmp")`, `(subpath "/private/var")`, `(subpath "/private/var/tmp")`, `(subpath "/private/var/folders")`, `(subpath "` + w.root + `")`, `"*:`,
	} {
		if strings.Contains(profile, forbidden) {
			t.Errorf("the profile contains %s", forbidden)
		}
	}
	if !strings.HasPrefix(profile, "(version 1)\n(deny default)\n(deny process-info* ") {
		t.Error("the profile does not deny by default")
	}
	if strings.Count(profile, "(allow network") != 1 || !strings.Contains(profile, fmt.Sprintf(`(allow network-outbound (remote tcp4 "localhost:%d"))`, w.sandbox.Model.Port)) {
		t.Errorf("unexpected network rules in %s", profile)
	}
	if strings.Count(profile, "(global-name ") != 1 {
		t.Errorf("unexpected system services in %s", profile)
	}
}
