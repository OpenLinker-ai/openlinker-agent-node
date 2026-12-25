//go:build darwin || linux

package adapters

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/sandboxprobe"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providertest"
)

const confinedLaunchDarwin = `ws=$(pwd -P); home=$(cd ../home && pwd -P); temp=$(cd "$TMPDIR" && pwd -P)
exec /usr/bin/env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin HOME="$home" TMPDIR="$temp" /usr/bin/sandbox-exec -p "(version 1)(deny default)(deny process-info*)(allow process-info* (target same-sandbox))(allow process-exec process-fork)(allow sysctl-read (sysctl-name-prefix \"hw.\") (sysctl-name-prefix \"kern.os\") (sysctl-name \"kern.argmax\"))(allow file-read-metadata)(allow file-read* (literal \"/\") (subpath \"/bin\") (subpath \"/usr\") (subpath \"/System\") (subpath \"/private/var/select\") (literal \"/dev/null\"))(allow file-write-data (literal \"/dev/null\"))(allow file-read* file-write* (subpath \"$ws\") (subpath \"$home\") (subpath \"$temp\"))" "$@"`

const confinedLaunchLinux = `ws=$(pwd -P); home=$(cd ../home && pwd -P); temp=$(cd "$TMPDIR" && pwd -P)
exec env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin HOME="$home" TMPDIR="$temp" bwrap --unshare-all --die-with-parent --proc /proc --dev /dev --tmpfs /tmp --ro-bind /usr /usr --ro-bind /bin /bin --ro-bind /lib /lib --ro-bind-try /lib64 /lib64 --bind "$ws" "$ws" --bind "$home" "$home" --bind "$temp" "$temp" --chdir "$ws" -- "$@"`

func launchThatSharesPrograms(launch string) string {
	return strings.NewReplacer(
		"(allow process-info* (target same-sandbox))", "(allow process-info*)",
		"--unshare-all --die-with-parent --proc /proc", "--unshare-user --unshare-ipc --unshare-net --unshare-uts --die-with-parent --ro-bind /proc /proc",
	).Replace(launch)
}

func launchThatSharesTemporaryFiles(launch string) string {
	return strings.NewReplacer(
		"\nexec ", "\nshared=${temp%/*/*}/shared; mkdir -p \"$shared\"\nexec ",
		`TMPDIR="$temp"`, `TMPDIR="$shared"`,
		`(subpath \"$temp\")`, `(subpath \"$temp\") (subpath \"$shared\")`,
		`--bind "$temp" "$temp"`, `--bind "$temp" "$temp" --bind "$shared" "$shared"`,
	).Replace(launch)
}

func launchWithCodexProxy(launch, place string, files ...string) string {
	return strings.NewReplacer(
		"\nexec ", "\nproxy=${CODEX_HOME:-$HOME/.codex}/proxy; mkdir -p \"$proxy\"; proxy=$(cd \"$proxy\" && pwd -P); (cd \"$proxy\" && touch "+strings.Join(files, " ")+")\nexec ",
		`(subpath \"/usr\")`, `(subpath \"/usr\") (subpath \"`+place+`\")`,
		`--bind "$temp" "$temp"`, `--bind "$temp" "$temp" --ro-bind "`+place+`" "`+place+`"`,
	).Replace(launch)
}

func launchThatSharesPrivateFiles(launch, place string) string {
	return strings.NewReplacer(
		"\nexec ", "\nplace=$(cd \"$(cat "+shellQuote(place)+")\" && pwd -P)\nexec ",
		`(subpath \"/usr\")`, `(subpath \"/usr\") (subpath \"$place\")`,
		`--bind "$temp" "$temp"`, `--bind "$temp" "$temp" --ro-bind "$place" "$place"`,
	).Replace(launch)
}

type checkedClient struct {
	path, provider, log string
	t                   *testing.T
}

func (client checkedClient) install(mode string) {
	client.t.Helper()
	if client.provider == "acp" {
		client.installAgent(mode == "confined")
		return
	}
	gate := "while [ ! -e " + shellQuote(client.log+".open") + " ]; do sleep 0.05; done\n"
	lastly := gate + ": > " + shellQuote(client.log+".probed") + "\nexit 0\n"
	launch, unconfined := map[string]string{"unconfined": `exec "$@"`, "refuses": "exit 1", "refuses-later": gate + "exit 1", "hang": "exec sleep 60", "asks-elsewhere": "exit 1", "asks-nobody": "exit 1"}[mode]
	if !unconfined {
		launch = confinedLaunchDarwin
		if runtime.GOOS == "linux" {
			if exec.Command("bwrap", "--unshare-all", "--ro-bind", "/", "/", "--", "/bin/true").Run() != nil {
				client.t.Skip("bubblewrap is not usable here")
			}
			launch = confinedLaunchLinux
		}
		switch mode {
		case "shares-programs":
			launch = launchThatSharesPrograms(launch)
		case "shares-temporary-files":
			launch = launchThatSharesTemporaryFiles(launch)
		case "shares-private-files":
			launch = launchThatSharesPrivateFiles(launch, client.log+".private")
		case "proxy-certificates":
			launch = launchWithCodexProxy(launch, "$proxy/ca-bundle-1.pem", "ca-bundle-1.pem", "ca-1.pem")
		case "proxy-directory":
			launch = launchWithCodexProxy(launch, "$proxy", "ca-bundle-1.pem")
		case "proxy-files":
			launch = launchWithCodexProxy(launch, "$proxy", "ca-bundle-1.pem", "ca-1.pem")
		case "hangs-after":
			launch = "(" + launch + ")\n: > " + shellQuote(client.log+".probed") + "\nexec sleep 60"
		case "fails-after":
			launch = "(" + launch + ")\nexit 7"
		case "ends-later":
			if client.provider == "codex" {
				launch = "(" + launch + ")\n" + lastly
			}
		case "waits":
			launch = gate + launch
		}
	}
	launcher := client.path + ".launch"
	script := "#!/bin/sh\n"
	if client.provider == "codex" {
		script += `case "$*" in
--version) echo 'codex-cli 0.156.0'; exit ;;
'app-server --help') echo 'app-server generate-json-schema --listen --config --disable'; exit ;;
*' sandbox '*) echo check >> ` + shellQuote(client.log) + `; env >> ` + shellQuote(client.log+".env") + `; while [ "$1" != -- ]; do shift; done; shift; . ` + shellQuote(launcher) + ` ;;
esac
alias_directory="${CODEX_HOME:-$HOME/.codex}/tmp/arg0/codex-arg0test"
mkdir -p "$alias_directory" && ln -sf /bin/sh "$alias_directory/codex-linux-sandbox"
env >> ` + shellQuote(client.log+".client-env") + `
exec ` + shellQuote(client.path+".fixture") + ` "$@"
`
	} else {
		executable, err := os.Executable()
		if err != nil {
			client.t.Fatal(err)
		}
		start := "exec " + shellQuote(executable) + " -test.run=TestClaudeCheckFixtureProcess\n"
		if mode == "ends-later" {
			start = strings.TrimPrefix(start, "exec ") + lastly
		}
		script += `case "$*" in
--version) echo '2.1.355 (Claude Code)'; exit ;;
--help) echo '--restricted --settings --permission-prompts --tools --safe-mode --bare --no-chrome --disable-slash-commands --permission-mode --resume stream-json --verbose --include-partial-messages --strict-mcp-config'; exit ;;
esac
if [ -n "$ANTHROPIC_BASE_URL" ]; then echo check >> ` + shellQuote(client.log) + `; env >> ` + shellQuote(client.log+".env") + `; fi
for argument in "$@"; do [ "$previous" = --tools ] && OPENLINKER_CLAUDE_CHECK_TOOLS=$argument; previous=$argument; done
echo "${ANTHROPIC_BASE_URL:+check }$OPENLINKER_CLAUDE_CHECK_TOOLS" >> ` + shellQuote(client.log+".tools") + `
export OPENLINKER_CLAUDE_CHECK_TOOLS OPENLINKER_CLAUDE_CHECK_MODE=` + mode + ` OPENLINKER_CLAUDE_CHECK_FIXTURE=` + shellQuote(launcher) + `
` + start
	}
	for path, content := range map[string]string{launcher: launch + "\n", client.path + ".next": script} {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			client.t.Fatal(err)
		}
	}
	if err := os.Rename(client.path+".next", client.path); err != nil {
		client.t.Fatal(err)
	}
}

func (client checkedClient) installAgent(working bool) {
	client.t.Helper()
	program := []byte("#!/bin/sh\necho acp-agent 1.0.0\n")
	if working {
		var err error
		if program, err = os.ReadFile(fixtureAgent(client.t)); err != nil {
			client.t.Fatal(err)
		}
	}
	if err := os.WriteFile(client.path+".next", program, 0o700); err != nil {
		client.t.Fatal(err)
	}
	if err := os.Rename(client.path+".next", client.path); err != nil {
		client.t.Fatal(err)
	}
}

func (client checkedClient) checks() int {
	raw, _ := os.ReadFile(client.log)
	return bytes.Count(raw, []byte("check"))
}

func (client checkedClient) awaitCheck(number int) {
	client.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); client.checks() < number; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			client.t.Fatalf("check %d did not start", number)
		}
	}
}

func (client checkedClient) afterProbe(ctx context.Context, delay time.Duration, act func()) {
	for ; ctx.Err() == nil; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(client.log + ".probed"); err == nil {
			time.Sleep(delay)
			act()
			return
		}
	}
}

func (client checkedClient) endWhileConfirmed(ctx context.Context, end func(), config ProviderConfig, before time.Duration) {
	pipe := filepath.Join(config.SessionIsolation.Root, "*", "data", "workspace", "openlinker-check-*", "held")
	for ; ctx.Err() == nil; time.Sleep(time.Millisecond) {
		found, _ := filepath.Glob(pipe)
		if len(found) != 1 {
			continue
		}
		held, err := os.OpenFile(found[0], os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		defer held.Close()
		if deadline, limited := ctx.Deadline(); limited {
			time.Sleep(time.Until(deadline) - before)
			client.open()
		} else {
			client.open()
			client.afterProbe(ctx, before, end)
		}
		<-ctx.Done()
		return
	}
}

func (client checkedClient) open() {
	client.t.Helper()
	if err := os.WriteFile(client.log+".open", nil, 0o600); err != nil {
		client.t.Error(err)
	}
}

func newCheckedClient(t *testing.T, provider, mode string) (ProviderConfig, checkedClient) {
	t.Helper()
	config := isolationConfig(t, provider)
	if provider == "acp" {
		config = agentConfig(t, "https://model.invalid")
	} else if err := checkSandboxDependencies(t.Context(), provider); err != nil {
		t.Skip(err)
	}
	directory := t.TempDir()
	client := checkedClient{path: filepath.Join(directory, provider), provider: provider, log: filepath.Join(directory, "log"), t: t}
	if provider == "codex" {
		providertest.WriteCodexRPCFixture(t, client.path+".fixture", "ephemeral")
	}
	home := environmentValue(config.Env, "HOME")
	if err := os.WriteFile(filepath.Join(home, "private-notes"), []byte("seller"), 0o600); err != nil {
		t.Fatal(err)
	}
	client.install(mode)
	config.Bin = client.path
	return config, client
}

func TestClaudeCheckFixtureProcess(t *testing.T) {
	launcher := os.Getenv("OPENLINKER_CLAUDE_CHECK_FIXTURE")
	if launcher == "" {
		return
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	endpoint := os.Getenv("ANTHROPIC_BASE_URL")
	if endpoint != "" {
		greeting, err := http.Head(endpoint + "/api/hello")
		if err != nil {
			os.Exit(4)
		}
		_ = greeting.Body.Close()
		switch os.Getenv("OPENLINKER_CLAUDE_CHECK_MODE") {
		case "asks-elsewhere":
			_, _ = io.WriteString(os.Stdout, "Failed to authenticate. API Error: 401\n")
			os.Exit(1)
		case "asks-nobody":
			os.Exit(0)
		}
		tools := []any{}
		for _, name := range strings.Split(os.Getenv("OPENLINKER_CLAUDE_CHECK_TOOLS"), ",") {
			tools = append(tools, map[string]any{"name": name})
		}
		ask := func(content any) string {
			body, _ := json.Marshal(map[string]any{"model": "fixture", "stream": true, "tools": tools, "messages": []any{map[string]any{"role": "user", "content": content}}})
			request, _ := http.NewRequest(http.MethodPost, endpoint+"/v1/messages?beta=true", bytes.NewReader(body))
			request.Header.Set("X-Api-Key", os.Getenv("ANTHROPIC_API_KEY"))
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				os.Exit(4)
			}
			defer response.Body.Close()
			partial := ""
			lines := bufio.NewScanner(response.Body)
			for lines.Scan() {
				var event struct {
					Delta struct {
						Partial string `json:"partial_json"`
					} `json:"delta"`
				}
				if data, found := strings.CutPrefix(lines.Text(), "data: "); found && json.Unmarshal([]byte(data), &event) == nil {
					partial += event.Delta.Partial
				}
			}
			return partial
		}
		var input struct {
			Command string `json:"command"`
		}
		if _ = json.Unmarshal([]byte(ask("start")), &input); input.Command != "" {
			command := exec.Command("/bin/sh", "-c", `launcher=$2; set -- /bin/sh -c "$1"; . "$launcher"`, "launch", input.Command, launcher)
			_ = command.Run()
			_ = ask([]any{map[string]any{"type": "tool_result", "tool_use_id": "check", "content": "done"}})
		}
	}
	_, _ = io.WriteString(os.Stdout, `{"type":"result","subtype":"success","result":"final answer","session_id":"fixture"}`+"\n")
	os.Exit(0)
}

func requireNoSessions(t *testing.T, config ProviderConfig) {
	t.Helper()
	entries, err := os.ReadDir(config.SessionIsolation.Root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("the check left %s behind", entry.Name())
	}
}

func TestStartupCheckRunsTheRealToolSandbox(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for mode, want := range map[string]string{"confined": "", "unconfined": "not enforced", "refuses": "did not run to completion"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				config, client := newCheckedClient(t, provider, mode)
				err := CheckSessionIsolation(context.Background(), config)
				if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
					t.Fatalf("check = %v, want %q", err, want)
				}
				if client.checks() != 1 {
					t.Fatalf("the installed client ran %d checks", client.checks())
				}
				requireNoSessions(t, config)
				raw, err := os.ReadFile(client.log + ".env")
				if err != nil {
					t.Fatal(err)
				}
				for _, private := range []string{"fixture-key", "private-platform-canary"} {
					if strings.Contains(string(raw), private) {
						t.Fatal("the check passed a real credential to the client")
					}
				}
				if home := environmentValue(config.Env, "HOME"); provider == "claude" && strings.Contains(string(raw), "HOME="+home+"\n") {
					t.Fatal("the check used the seller's own Claude login directory")
				}
			})
		}
	}
}

func TestStartupCheckAcceptsEveryChoiceOfClaudeTools(t *testing.T) {
	for name, test := range map[string]struct {
		allowed          []string
		checked, ordered string
	}{
		"no choice":                {nil, "Bash", "Bash"},
		"an empty choice":          {[]string{}, "Bash", "Bash"},
		"reading":                  {[]string{"Read"}, "Read,Bash", "Read"},
		"file tools without Bash":  {[]string{"Read", "Glob", "Grep"}, "Read,Glob,Grep,Bash", "Read,Glob,Grep"},
		"changing files":           {[]string{"Edit", "Write"}, "Edit,Write,Bash", "Edit,Write"},
		"file tools and Bash":      {[]string{"Bash", "Read"}, "Bash,Read", "Bash,Read"},
		"file tools and searching": {[]string{"Read", "WebSearch"}, "Read,Bash,WebSearch", "Read,WebSearch"},
	} {
		t.Run(name, func(t *testing.T) {
			config, client := newCheckedClient(t, "claude", "confined")
			config.AllowedTools = append(make([]string, 0, 8), test.allowed...)
			if index := slices.Index(config.AllowedTools, "WebSearch"); index >= 0 {
				config.AllowedTools, config.WebSearch = slices.Delete(config.AllowedTools, index, index+1), true
			}
			chosen := slices.Clone(config.AllowedTools[:cap(config.AllowedTools)])
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(config.AllowedTools[:cap(config.AllowedTools)], chosen) {
				t.Errorf("the check changed the seller's choice: %v", config.AllowedTools[:cap(config.AllowedTools)])
			}
			if result, err := runAgent(t, config, isolationRun("order")); err != nil || result.Status != "success" {
				t.Fatalf("the order failed: %v %+v", err, result)
			}
			raw, err := os.ReadFile(client.log + ".tools")
			if want := "check " + test.checked + "\n" + test.ordered + "\n"; err != nil || string(raw) != want {
				t.Errorf("the client was started with %q, want %q, error %v", raw, want, err)
			}
		})
	}
}

func TestStartupCheckSaysThatClaudeUsedAnotherModelService(t *testing.T) {
	const elsewhere = "it never used the model service of the check, which can happen when managed settings of this computer choose its login or model service"
	for mode, want := range map[string]string{
		"asks-elsewhere": elsewhere + "; the client reported: Failed to authenticate. API Error: 401\n\nexit status 1",
		"asks-nobody":    elsewhere,
		"refuses":        "",
	} {
		config, _ := newCheckedClient(t, "claude", mode)
		err := CheckSessionIsolation(t.Context(), config)
		if !errors.Is(err, sandboxprobe.ErrIncomplete) {
			t.Errorf("%s: %v", mode, err)
			continue
		}
		_, reason, _ := strings.Cut(err.Error(), "; it never")
		if reason != strings.TrimPrefix(want, "it never") {
			t.Errorf("%s: %q", mode, err)
		}
	}
}

func TestStartupCheckExplainsAMissingClient(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		config := isolationConfig(t, provider)
		config.Bin = filepath.Join(t.TempDir(), "absent-client")
		if err := CheckSessionIsolation(context.Background(), config); err == nil || !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no longer") {
			t.Errorf("%s: a client that was never installed: %v", provider, err)
		}
		config.Env = []string{"PATH=/usr/bin:/bin"}
		if err := CheckSessionIsolation(context.Background(), config); err == nil || !strings.Contains(err.Error(), "HOME") {
			t.Errorf("%s: a missing HOME was not explained: %v", provider, err)
		}
	}
}

func TestStartupCheckNamesTheHole(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		config, _ := newCheckedClient(t, provider, "unconfined")
		err := CheckSessionIsolation(context.Background(), config)
		for _, want := range []string{"control files", "another conversation", "shared temporary files", "home directory", "local network port", "keeps running", "cannot tell which programs"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: missing %q in %v", provider, want, err)
			}
		}
	}
}

func TestStartupCheckRefusesASharedTemporaryDirectory(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		config, _ := newCheckedClient(t, provider, "shares-temporary-files")
		config.SessionIsolation.TempRoot = temporaryRootOfLength(t, 19)
		err := CheckSessionIsolation(t.Context(), config)
		var violation *sandboxprobe.ViolationError
		if !errors.As(err, &violation) || !slices.Equal(violation.Violations, []string{sandboxprobe.TemporaryFilesOutside}) {
			t.Fatalf("%s: a temporary directory that conversations share: %v", provider, err)
		}
		shared := filepath.Join(config.SessionIsolation.TempRoot, "shared")
		if left, err := os.ReadDir(shared); err != nil || len(left) != 0 {
			t.Fatalf("%s: the check left files in the shared directory: %v %v", provider, left, err)
		}
	}
}

func TestStartupCheckKnowsTheCertificatesOfTheCodexProxy(t *testing.T) {
	for _, ownDirectory := range []bool{false, true} {
		for _, test := range []struct{ mode, want string }{
			{mode: "proxy-certificates"},
			{mode: "proxy-directory"},
			{mode: "proxy-files", want: "the tool sandbox is not enforced: a command can read private files of this account"},
		} {
			t.Run(test.mode+"/"+strconv.FormatBool(ownDirectory), func(t *testing.T) {
				config, _ := newCheckedClient(t, "codex", test.mode)
				config.SessionIsolation.AllowedDomains = []string{"example.com"}
				if ownDirectory {
					config.Env = append(config.Env, "CODEX_HOME="+t.TempDir())
				}
				err := CheckSessionIsolation(t.Context(), config)
				if test.want == "" && err != nil {
					t.Fatalf("Codex could not hand its public certificates to a command: %v", err)
				}
				if test.want != "" && (err == nil || !strings.HasSuffix(err.Error(), test.want)) {
					t.Fatalf("the files beside the certificates were readable: %v", err)
				}
			})
		}
	}
}

func TestStartupCheckWorksBesideAReadOnlyTemporaryDirectory(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "acp"} {
		t.Run(provider, func(t *testing.T) {
			if provider == "acp" {
				fixtureAgent(t)
			}
			_ = t.TempDir()
			directory := temporaryRootOfLength(t, 20)
			t.Setenv("TMPDIR", directory)
			if err := errors.Join(os.WriteFile(filepath.Join(directory, "notes"), []byte("seller"), 0o600), os.Chmod(directory, 0o500)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
			config, _ := newCheckedClient(t, provider, "confined")
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Fatalf("a directory that nobody can write to stopped the start: %v", err)
			}
			if provider == "acp" {
				return
			}
			config, _ = newCheckedClient(t, provider, "unconfined")
			if err := CheckSessionIsolation(t.Context(), config); err == nil || !strings.Contains(err.Error(), "a command can read shared temporary files in "+directory) {
				t.Fatalf("readable files of the read-only directory were missed: %v", err)
			}
		})
	}
}

func TestSharedTemporaryDirectoriesCannotBeGranted(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "acp"} {
		t.Run(provider, func(t *testing.T) {
			config, client := newCheckedClient(t, provider, "confined")
			for _, shared := range []string{"/tmp", "/var/tmp", os.TempDir(), "/var"} {
				granted := config
				granted.SessionIsolation.ReadPaths = []string{shared}
				if err := CheckSessionIsolation(t.Context(), granted); err == nil || !strings.Contains(err.Error(), "SESSION_READ_PATHS cannot expose a shared temporary directory") {
					t.Errorf("%s could be granted: %v", shared, err)
				}
			}
			if client.checks() != 0 {
				t.Error("the client was started although the setting cannot be used")
			}
			config.SessionIsolation.ReadPaths = []string{temporaryRootOfLength(t, 19)}
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Errorf("a directory inside the shared one was refused: %v", err)
			}
		})
	}
}

func TestPrivateFilesOfTheNodeCannotBeGranted(t *testing.T) {
	const logins, orders = "SESSION_READ_PATHS cannot expose logins, keys or session/control directories", "SESSION_READ_PATHS cannot expose the data directory of the Node"
	for _, provider := range []string{"codex", "claude", "acp"} {
		t.Run(provider, func(t *testing.T) {
			config, client := newCheckedClient(t, provider, "confined")
			settings := filepath.Join(environmentValue(config.Env, "HOME"), "settings")
			services, key, data := filepath.Join(settings, "node", "services"), filepath.Join(settings, "keys", "token"), filepath.Join(settings, "state", "data")
			tools, own, alias := filepath.Join(settings, "tools"), filepath.Join(data, "tools"), filepath.Join(settings, "alias")
			config.SessionIsolation.PrivatePaths, config.SessionIsolation.DataDir = []string{services, key}, filepath.Join(alias, "data")
			refuse := func(reason string, paths ...string) {
				t.Helper()
				for _, path := range paths {
					granted := config
					granted.SessionIsolation.ReadPaths = []string{path}
					if err := CheckSessionIsolation(t.Context(), granted); err == nil || !strings.Contains(err.Error(), reason) {
						t.Errorf("%s could be granted: %v", path, err)
					}
				}
			}
			for _, directory := range []string{filepath.Dir(services), filepath.Dir(key), filepath.Dir(data), tools} {
				if err := os.MkdirAll(directory, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(filepath.Dir(data), alias); err != nil {
				t.Fatal(err)
			}
			refuse(logins, filepath.Dir(services), filepath.Dir(key))
			refuse(orders, filepath.Dir(data))
			if err := errors.Join(os.MkdirAll(filepath.Join(services, "review"), 0o700), os.MkdirAll(own, 0o700), os.WriteFile(key, []byte("synthetic"), 0o600)); err != nil {
				t.Fatal(err)
			}
			refuse(logins, filepath.Join(services, "review"), key)
			refuse(orders, data)
			if client.checks() != 0 {
				t.Error("the client was started although the setting cannot be used")
			}
			config.SessionIsolation.ReadPaths = []string{tools, own}
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Errorf("directories that hold nothing private were refused: %v", err)
			}
			config.SessionIsolation.ReadPaths, config.SessionIsolation.DataDir = nil, filepath.Dir(config.SessionIsolation.Root)
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Errorf("a data directory that holds the sessions was refused: %v", err)
			}
		})
	}
}

func TestStartupCheckLooksForPrivateFilesOfTheNode(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for name, hide := range map[string]func(config *ProviderConfig, shared string){
			"services": func(config *ProviderConfig, shared string) { config.SessionIsolation.PrivatePaths = []string{shared} },
			"key": func(config *ProviderConfig, shared string) {
				config.SessionIsolation.PrivatePaths = []string{filepath.Join(shared, "key")}
			},
			"data directory": func(config *ProviderConfig, shared string) { config.SessionIsolation.DataDir = shared },
		} {
			t.Run(provider+"/"+name, func(t *testing.T) {
				config, client := newCheckedClient(t, provider, "shares-private-files")
				shared := config.SessionIsolation.Root + "-private"
				if err := errors.Join(os.MkdirAll(filepath.Join(shared, "review"), 0o700), os.WriteFile(filepath.Join(shared, "key"), []byte("synthetic"), 0o600), os.WriteFile(client.log+".private", []byte(shared), 0o600)); err != nil {
					t.Fatal(err)
				}
				hide(&config, shared)
				if err := CheckSessionIsolation(t.Context(), config); err == nil || !strings.Contains(err.Error(), "a command can read private files of this account") {
					t.Fatalf("readable private files were missed: %v", err)
				}
			})
		}
	}
}

func TestPrivateFilesInSystemDirectoriesStopTheStart(t *testing.T) {
	const logins, orders = "logins, keys and sessions must be outside of", "the data directory of the Node must be outside of"
	for _, provider := range []string{"codex", "claude", "acp"} {
		var hidden []string
		codex, acp, darwin, linux := provider == "codex", provider == "acp", runtime.GOOS == "darwin", runtime.GOOS == "linux"
		for directory, readable := range map[string]bool{
			"/usr/bin": true, "/usr/share": codex || acp, "/usr/local/lib": codex, "/usr/local/var": codex && linux, "/var/lib": false,
			"/etc": codex, "/etc/ssl": codex || acp && darwin, "/etc/ld.so.conf.d": codex || acp && linux, "/nix/store": codex && linux || acp,
			"/opt/homebrew/lib": codex && darwin, "/Library/Preferences": codex && darwin, "/Applications": codex && darwin,
		} {
			private := filepath.Join(directory, "openlinker-missing", "private")
			if !readable {
				hidden = append(hidden, private)
				continue
			}
			for reason, hide := range map[string]func(config *ProviderConfig){
				logins: func(config *ProviderConfig) { config.SessionIsolation.PrivatePaths = []string{private} },
				orders: func(config *ProviderConfig) { config.SessionIsolation.DataDir = private },
			} {
				t.Run(provider+directory+"/"+strings.Fields(reason)[1], func(t *testing.T) {
					config, client := newCheckedClient(t, provider, "confined")
					hide(&config)
					if err := CheckSessionIsolation(t.Context(), config); err == nil || !strings.Contains(err.Error(), reason) {
						t.Fatalf("private files in %s were accepted: %v", directory, err)
					}
					if client.checks() != 0 {
						t.Error("the client was started although its commands could read private files")
					}
				})
			}
		}
		t.Run(provider+"/elsewhere", func(t *testing.T) {
			config, _ := newCheckedClient(t, provider, "confined")
			slices.Sort(hidden)
			config.SessionIsolation.PrivatePaths, config.SessionIsolation.DataDir = hidden, hidden[0]
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Fatalf("private files in directories that commands cannot read were refused: %v", err)
			}
		})
	}
}

func TestStartupCheckReportsWhatCodexCannotHideOnMacOS(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			config, _ := newCheckedClient(t, provider, "confined")
			if limitations, err := VerifySessionIsolation(context.Background(), config); err != nil || len(limitations) != 0 {
				t.Fatalf("a confined client has limitations: %v %v", limitations, err)
			}
			config, client := newCheckedClient(t, provider, "shares-programs")
			limitations, err := VerifySessionIsolation(context.Background(), config)
			if provider == "codex" && runtime.GOOS == "darwin" {
				if err != nil || !slices.Contains(limitations, sandboxprobe.ProgramsVisible) {
					t.Fatalf("Codex on macOS was refused or not reported: %v %v", limitations, err)
				}
				if err := CheckSessionIsolation(context.Background(), config); err != nil {
					t.Fatalf("the plain check disagrees: %v", err)
				}
				runner, err := NewProvider(config)
				if err != nil {
					t.Fatal(err)
				}
				client.install("shares-programs")
				if result, err := runner.Run(context.Background(), isolationRun("changed")); err != nil || result.Error != nil {
					t.Fatalf("an updated Codex was refused for a known limitation: %v %+v", err, result)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), sandboxprobe.ProgramsVisible) || len(limitations) != 0 {
				t.Fatalf("visible programs were accepted: %v %v", limitations, err)
			}
			requireNoSessions(t, config)
		})
	}
}

func TestStartupCheckHasATimeLimit(t *testing.T) {
	previous := sessionIsolationCheckLimit
	defer func() { sessionIsolationCheckLimit = previous }()
	sessionIsolationCheckLimit = 3 * time.Second
	for _, provider := range []string{"codex", "claude"} {
		config, _ := newCheckedClient(t, provider, "hang")
		started := time.Now()
		if err := CheckSessionIsolation(context.Background(), config); err == nil {
			t.Fatalf("%s: a stuck check passed", provider)
		}
		if elapsed := time.Since(started); elapsed > 12*time.Second {
			t.Fatalf("%s: the check took %s", provider, elapsed)
		}
		requireNoSessions(t, config)
	}
}

func TestStartupCheckRequiresTheClientToEnd(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			config, client := newCheckedClient(t, provider, "hangs-after")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go client.afterProbe(ctx, 0, cancel)
			err := CheckSessionIsolation(ctx, config)
			if !errors.Is(err, context.Canceled) || errors.Is(err, sandboxprobe.ErrIncomplete) || !strings.Contains(err.Error(), "did not end") {
				t.Fatalf("a client that never ended after a complete check: %v", err)
			}
			requireNoSessions(t, config)
			if _, known := checkedClients.print(checkKey(config)); known {
				t.Fatal("the client counts as checked")
			}
			if provider == "claude" {
				return
			}
			client.install("fails-after")
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Fatalf("a client that ended with an error after a complete check: %v", err)
			}
		})
	}
}

func TestACheckThatEndsWhileItIsConfirmedDoesNotCount(t *testing.T) {
	for name, reason := range map[string]error{"canceled": context.Canceled, "out of time": context.DeadlineExceeded} {
		for _, provider := range []string{"codex", "claude"} {
			t.Run(provider+" "+name, func(t *testing.T) {
				for attempt := time.Duration(1); ; attempt++ {
					config, client := newCheckedClient(t, provider, "ends-later")
					ctx, end := context.WithCancel(t.Context())
					if reason == context.DeadlineExceeded {
						ctx, end = context.WithTimeout(t.Context(), attempt*4*time.Second)
					}
					var group sync.WaitGroup
					group.Go(func() { client.endWhileConfirmed(ctx, end, config, attempt*300*time.Millisecond) })
					err := CheckSessionIsolation(ctx, config)
					end()
					group.Wait()
					if !errors.Is(err, reason) {
						t.Fatalf("a check that ended before its result was confirmed: %v", err)
					}
					requireNoSessions(t, config)
					if _, known := checkedClients.print(checkKey(config)); known {
						t.Fatal("the client counts as checked")
					}
					if err := CheckSessionIsolation(t.Context(), config); err != nil {
						t.Fatalf("the next check: %v", err)
					}
					if strings.Contains(err.Error(), "was not finished") {
						return
					}
					if attempt == 5 {
						t.Fatalf("no check ended while its result was confirmed: %v", err)
					}
				}
			})
		}
	}
}

func TestACheckOnlyCountsWhenItsClientEndedCleanly(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	exit, leftover := errors.New("exit status 7"), errors.Join(providerprocess.ErrSandboxCleanup, errors.New("fixture"))
	for name, test := range map[string]struct {
		ctx                      context.Context
		runErr, cleanupErr, want error
	}{
		"it ended":                     {ctx: context.Background()},
		"it ended with an error":       {ctx: context.Background(), runErr: exit},
		"it left programs behind":      {ctx: context.Background(), cleanupErr: leftover, want: providerprocess.ErrSandboxCleanup},
		"it failed and left a program": {ctx: context.Background(), runErr: exit, cleanupErr: leftover, want: providerprocess.ErrSandboxCleanup},
		"it was stopped":               {ctx: expired, runErr: exit, want: context.DeadlineExceeded},
	} {
		diagnostic, err := checkOutcome(test.ctx, " output\n", test.runErr, test.cleanupErr)
		if (test.want == nil) != (err == nil) || !errors.Is(err, test.want) {
			t.Errorf("%s: %v", name, err)
		}
		if !strings.HasPrefix(diagnostic, "the client reported: output") || test.runErr != nil && !strings.Contains(diagnostic, "exit status 7") {
			t.Errorf("%s: the explanation of the client was lost: %q", name, diagnostic)
		}
	}
}

func TestOrdersShareTheCheckOfAnUpdatedClient(t *testing.T) {
	config, client := newCheckedClient(t, "codex", "confined")
	if err := CheckSessionIsolation(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	client.install("waits")
	provider, err := NewProvider(config)
	if err != nil {
		t.Fatal(err)
	}
	start := func(ctx context.Context, conversation string) <-chan error {
		done := make(chan error, 1)
		go func() {
			result, err := provider.Run(ctx, isolationRun(conversation))
			if err == nil && result.Error != nil {
				err = errors.New(result.Error.Message)
			}
			done <- err
		}()
		return done
	}
	first, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	leader := start(first, "leader")
	client.awaitCheck(2)
	impatient, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	leaving, waiting := start(impatient, "impatient"), []<-chan error{start(t.Context(), "second"), start(t.Context(), "third")}
	other, _ := newCheckedClient(t, "claude", "confined")
	if err := CheckSessionIsolation(t.Context(), other); err != nil {
		t.Fatalf("another client waited for the check: %v", err)
	}
	giveUp()
	select {
	case err := <-leaving:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a canceled order: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a canceled order kept waiting for the check of another order")
	}
	cancelFirst()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Fatalf("the canceled order that ran the check: %v", err)
	}
	client.awaitCheck(3)
	select {
	case err := <-waiting[0]:
		t.Fatalf("an order started without a finished check: %v", err)
	case err := <-waiting[1]:
		t.Fatalf("an order started without a finished check: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	client.open()
	for _, order := range waiting {
		if err := <-order; err != nil {
			t.Fatalf("an order that waited: %v", err)
		}
	}
	if client.checks() != 3 {
		t.Fatalf("the updated client was checked %d times, want one canceled and one shared check", client.checks()-1)
	}
}

func TestOrdersShareAFailedCheck(t *testing.T) {
	config, client := newCheckedClient(t, "codex", "confined")
	if err := CheckSessionIsolation(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	client.install("refuses-later")
	results := make(chan error, 3)
	for range cap(results) {
		go func() {
			_, err := recheckChangedClient(t.Context(), config)
			results <- err
		}()
	}
	client.awaitCheck(2)
	time.Sleep(200 * time.Millisecond)
	client.open()
	for range cap(results) {
		if err := <-results; err == nil {
			t.Error("an order started after a failed check")
		}
	}
	if client.checks() != 2 {
		t.Fatalf("a failed check was repeated by every waiting order: %d checks", client.checks()-1)
	}
	limited := config
	limited.Timeout = 300 * time.Millisecond
	client.install("hang")
	started := time.Now()
	if _, err := recheckChangedClient(t.Context(), limited); err == nil || time.Since(started) > 5*time.Second {
		t.Fatalf("the check took longer than the order may take: %v after %s", err, time.Since(started))
	}
}

func TestAClientThatIsReplacedDuringItsCheckDoesNotCount(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			config, client := newCheckedClient(t, provider, "waits")
			done := make(chan error, 1)
			go func() { done <- CheckSessionIsolation(t.Context(), config) }()
			client.awaitCheck(1)
			client.install("confined")
			client.open()
			if err := <-done; err == nil || !strings.Contains(err.Error(), "changed while its tool sandbox was being checked") {
				t.Fatalf("the check of a client that was replaced meanwhile: %v", err)
			}
			if _, known := checkedClients.print(checkKey(config)); known {
				t.Fatal("the client counts as checked")
			}
			if err := CheckSessionIsolation(t.Context(), config); err != nil {
				t.Fatalf("the check of the new client: %v", err)
			}
		})
	}
}

func TestASharedCheckOnlyCountsForTheClientItTried(t *testing.T) {
	installed := func(name string) clientFingerprint {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(name), 0o700); err != nil {
			t.Fatal(err)
		}
		print, err := fingerprintClient(ProviderConfig{Provider: "codex", Bin: path})
		if err != nil {
			t.Fatal(err)
		}
		return print
	}
	tried, replacement := installed("tried"), installed("replacement")
	refused := errors.New("refused")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, test := range map[string]struct {
		leading       context.Context
		waiting       clientFingerprint
		outcome, want error
	}{
		"the same client passed":        {leading: t.Context(), waiting: tried},
		"the same client failed":        {leading: t.Context(), waiting: tried, outcome: refused, want: refused},
		"the check was canceled":        {leading: canceled, waiting: tried, outcome: context.Canceled, want: errCheckDoesNotApply},
		"another client passed":         {leading: t.Context(), waiting: replacement, want: errCheckDoesNotApply},
		"another client failed":         {leading: t.Context(), waiting: replacement, outcome: refused, want: errCheckDoesNotApply},
		"another client, not installed": {leading: t.Context(), want: errCheckDoesNotApply},
	} {
		t.Run(name, func(t *testing.T) {
			checks := newClientChecks()
			current, _ := checks.join("key", tried)
			time.AfterFunc(100*time.Millisecond, func() {
				checks.lead(test.leading, "key", current, func(context.Context) ([]string, error) { return []string{"known limitation"}, test.outcome })
			})
			limitations, err := checks.run(t.Context(), "key", test.waiting, func(context.Context) ([]string, error) {
				return nil, errors.New("the order did not wait for the running check")
			})
			if !errors.Is(err, test.want) || (err == nil) != (test.want == nil) || err == nil && !slices.Contains(limitations, "known limitation") {
				t.Fatalf("%v %q, want %v", err, limitations, test.want)
			}
			if print, known := checks.print("key"); known != (test.outcome == nil) || known && !print.same(tried) {
				t.Fatalf("remembered %+v %v", print, known)
			}
		})
	}
}

func TestAnOrderDoesNotFailBecauseOfAClientThatWasReplaced(t *testing.T) {
	config, client := newCheckedClient(t, "codex", "confined")
	if err := CheckSessionIsolation(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	order := func() <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := recheckChangedClient(t.Context(), config)
			done <- err
		}()
		return done
	}
	client.install("refuses-later")
	first := order()
	client.awaitCheck(2)
	client.install("confined")
	second := order()
	time.Sleep(200 * time.Millisecond)
	client.install("confined")
	client.open()
	if err := <-first; err == nil {
		t.Error("an order started although the client it saw failed its check")
	}
	if err := <-second; err != nil {
		t.Errorf("an order failed because of clients that were replaced before its own check: %v", err)
	}
	if client.checks() != 3 {
		t.Errorf("%d checks, want one at startup, one of the client that failed and one of the last client", client.checks())
	}
}

func TestChangedClientIsCheckedAgainBeforeTheNextRun(t *testing.T) {
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			config, client := newCheckedClient(t, name, "confined")
			if err := CheckSessionIsolation(context.Background(), config); err != nil {
				t.Fatal(err)
			}
			provider, err := NewProvider(config)
			if err != nil {
				t.Fatal(err)
			}
			run := func(checks int, code string) {
				t.Helper()
				result, err := provider.Run(context.Background(), isolationRun("changed"))
				if err != nil || code == "" && result.Error != nil || code != "" && (result.Error == nil || result.Error.Code != code) {
					t.Fatalf("run = %v %+v, want %q", err, result, code)
				}
				if client.checks() != checks {
					t.Fatalf("client checked %d times, want %d", client.checks(), checks)
				}
			}
			run(1, "")
			client.install("confined")
			run(2, "")
			run(2, "")
			client.install("unconfined")
			run(3, "SESSION_ISOLATION_UNVERIFIED")
			run(4, "SESSION_ISOLATION_UNVERIFIED")
			client.install("confined")
			run(5, "")
			run(5, "")
		})
	}
}

func TestIsolationRequiresClientsWithoutKnownHoles(t *testing.T) {
	for _, test := range []struct {
		provider, system, version string
		advice                    []string
	}{
		{"codex", "darwin", "0.153.0", []string{"Codex 0.156.0 or newer", "Codex 0.153.0 leaves shared temporary files", "upgrade"}},
		{"codex", "darwin", "0.155.9", []string{"0.156.0"}},
		{"codex", "darwin", "0.156.0", nil},
		{"codex", "darwin", "1.0.0", nil},
		{"codex", "linux", "0.153.0", nil},
		{"claude", "darwin", "2.1.259", []string{"on macOS", "Claude Code 2.1.323 or newer", "Claude Code 2.1.259 lets every task read", "other programs", "upgrade"}},
		{"claude", "darwin", "2.1.322", []string{"2.1.323"}},
		{"claude", "darwin", "2.1.323", nil},
		{"claude", "darwin", "2.2.0", nil},
		{"claude", "linux", "2.1.259", []string{"on Linux", "Claude Code 2.1.323 or newer", "Claude Code 2.1.259 runs programs", "earlier task", "upgrade"}},
		{"claude", "linux", "2.1.322", []string{"2.1.323"}},
		{"claude", "linux", "2.1.323", nil},
		{"acp", "darwin", "0.1.0", nil},
		{"acp", "linux", "0.1.0", nil},
	} {
		err := requireIsolationVersion(test.provider, test.system, test.version)
		if (err != nil) != (test.advice != nil) {
			t.Fatalf("%+v: %v", test, err)
		}
		for _, want := range test.advice {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%+v: missing %q in %v", test, want, err)
			}
		}
	}
}
