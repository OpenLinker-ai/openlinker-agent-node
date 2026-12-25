//go:build darwin || linux

package adapters

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/imageinput"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/skillpackages"
)

const (
	skillAgent       = "55555555-5555-4555-8555-555555555555"
	useSkillPackages = `usable=
for reference in ` + skillpackages.DirectoryName + `/` + skillAgent + `/*/references/example.txt; do [ ! -f "$reference" ] || [ "$(/usr/bin/head -c 100 "$reference")" != "versioned reference" ] || usable=yes; done
[ "$usable" ] || exit 4
`
	useAttachments = `for attachment in ` + imageinput.DirectoryName + `/*/*; do test -s "$attachment" || exit 5; done` + "\n"
	useOwnOfClaude = `/bin/mkdir -p .claude && /bin/ls .claude > /dev/null && : > .claude/settings.$$ || exit 6` + "\n"
	eachOfNode     = `for directory in .openlinker-*; do /bin/rm -rf "$directory"; `
)

var directorySabotage = map[string]string{
	"nothing":                    ":",
	"no write permission":        "/bin/chmod -R a-w .",
	"no permission at all":       `/usr/bin/find . -depth -exec /bin/chmod 000 {} \;`,
	"no search permission":       "/bin/chmod -R 644 .",
	"closed directories of Node": "/bin/chmod 000 .openlinker-*",
	"removed":                    "/bin/rm -rf .openlinker-*",
	"files":                      eachOfNode + `: > "$directory"; done`,
	"pipes":                      eachOfNode + `/usr/bin/mkfifo "$directory"; done`,
	"links to the outside":       eachOfNode + `/bin/ln -s "$OUTSIDE" "$directory"; done`,
	"links to a neighbor":        eachOfNode + `/bin/mkdir -p kept; /bin/ln -s kept "$directory"; done`,
	"pipes for files":            `for file in $(/usr/bin/find ` + skillpackages.DirectoryName + ` -type f); do /bin/rm -f "$file"; /usr/bin/mkfifo "$file"; done`,
	"enormous files":             `for file in $(/usr/bin/find ` + skillpackages.DirectoryName + ` -type f); do /bin/chmod u+w "$file"; /bin/dd if=/dev/null of="$file" bs=1 seek=8589934592 2>/dev/null; done`,
}

var macOSDirectorySabotage = map[string]string{
	"access rules":                     denyEverythingOnMacOS,
	"immutable":                        "/usr/bin/chflags -R uchg .",
	"access rules and immutable files": denyEverythingOnMacOS + "; /usr/bin/chflags uchg .",
}

const denyEverythingOnMacOS = `/usr/bin/find . -depth -exec /bin/chmod +a 'everyone deny read,write,execute,delete,append,readattr,writeattr,readextattr,writeextattr,readsecurity,writesecurity,chown,file_inherit,directory_inherit' {} \;`

func unlock(path string) {
	commands := `/bin/chmod u+rwx "$1"`
	if runtime.GOOS == "darwin" {
		commands = `/bin/chmod -N "$1"; /usr/bin/chflags nouchg "$1"; /bin/chmod -N "$1"; ` + commands
	}
	_ = exec.Command("/bin/sh", "-c", commands, "sh", path).Run()
	entries, _ := os.ReadDir(path)
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink == 0 {
			unlock(filepath.Join(path, entry.Name()))
		}
	}
}

func skillOrder(provider string) RunContext {
	run := isolationRun("directories")
	run.AgentID, run.PackageSnapshot = skillAgent, testPackageSnapshot(provider, "PRIVATE")
	run.Emit = func(string, any) error { return nil }
	return run
}

func runInTime(t *testing.T, provider Provider, run RunContext) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		result, err := provider.Run(t.Context(), run)
		if err == nil && result.Error != nil {
			err = errors.New(result.Error.Code + ": " + result.Error.Message)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the order never ended")
	}
}

func TestOrdersContinueWhateverACommandDidToTheDirectoriesOfNode(t *testing.T) {
	useCodexImageServer(t)
	sabotage := map[string]string{}
	for name, command := range directorySabotage {
		sabotage[name] = command
	}
	if runtime.GOOS == "darwin" {
		for name, command := range macOSDirectorySabotage {
			sabotage[name] = command
		}
	}
	for _, name := range []string{"codex", "claude"} {
		for title, command := range sabotage {
			t.Run(name+"/"+title, func(t *testing.T) {
				outside := t.TempDir()
				if err := os.WriteFile(filepath.Join(outside, "file"), []byte("of the seller"), 0o600); err != nil {
					t.Fatal(err)
				}
				use := useSkillPackages + map[string]string{"codex": useAttachments, "claude": useOwnOfClaude}[name]
				provider, config := supervisedProvider(t, name, use+"OUTSIDE="+shellQuote(outside)+"\n"+command+" || :", sessionsandbox.Limits{})
				t.Cleanup(func() { unlock(config.SessionIsolation.Root) })
				run := skillOrder(name)
				if name == "codex" {
					config.CodexImageInput = true
					provider = CodexProvider{Config: config}
					run.Input = map[string]any{"image_url": "https://example.com/photo", "note": "describe"}
				}
				for range 3 {
					runInTime(t, provider, run)
					left, _ := filepath.Glob(filepath.Join(onlySessionWorkspace(t, config), imageinput.DirectoryName, "*", "*"))
					if len(left) != 0 {
						t.Fatalf("attachments were left behind: %v", left)
					}
				}
				if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 {
					t.Fatalf("files outside of the session changed: %v %v", entries, err)
				}
			})
		}
	}
}

func TestIsolatedOrdersNeverRunGitInTheirWorkspace(t *testing.T) {
	const plant = "/bin/mkdir -p .git/objects .git/refs; [ -s .git/HEAD ] || echo 'ref: refs/heads/main' > .git/HEAD; [ -s .git/config ] || printf '[core]\\n\\trepositoryformatversion = 0\\n' > .git/config"
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("this computer has no Git")
	}
	for _, name := range []string{"codex", "claude"} {
		for _, isolated := range []bool{true, false} {
			t.Run(name+map[bool]string{true: " isolated", false: " not isolated"}[isolated], func(t *testing.T) {
				directory, workspace := t.TempDir(), t.TempDir()
				calls := filepath.Join(directory, "calls")
				if err := os.WriteFile(filepath.Join(directory, "git"), []byte("#!/bin/sh\necho called >> "+shellQuote(calls)+"\nexec "+shellQuote(real)+" \"$@\"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
				provider, config := supervisedProvider(t, name, plant, sessionsandbox.Limits{})
				if !isolated {
					config.SessionIsolation, config.Workspace, config.SessionStore = sessionsandbox.Config{}, workspace, filepath.Join(directory, "sessions.json")
					if provider, err = NewProvider(config); err != nil {
						t.Fatal(err)
					}
				}
				for range 2 {
					runInTime(t, provider, skillOrder(name))
				}
				if _, err := os.Stat(calls); (err == nil) == isolated {
					t.Fatalf("Git was called: %v, isolated: %v", err == nil, isolated)
				}
			})
		}
	}
}
