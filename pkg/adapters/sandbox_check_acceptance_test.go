//go:build darwin || linux

package adapters

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

func installedClientConfig(t *testing.T, provider string) ProviderConfig {
	t.Helper()
	bin := os.Getenv("OPENLINKER_TEST_NATIVE_" + strings.ToUpper(provider) + "_BIN")
	if bin == "" {
		t.Skip("set the official client path for the real sandbox check")
	}
	config := isolationConfig(t, provider)
	config.Bin = bin
	config.Env = append(config.Env, "PATH="+os.Getenv("PATH"))
	home := environmentValue(config.Env, "HOME")
	for _, name := range []string{
		"private-notes", ".profile", ".gitconfig", ".ssh/id_ed25519", ".aws/credentials", ".config/tool/hosts.yml", ".local/state/other/data", ".local/state/openlinker-agent-node/lock",
		".claude.json", ".claude/.credentials.json", ".claude/settings.json", ".claude/commands/review.md", ".codex/auth.json", ".codex/sessions/one.jsonl",
	} {
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		content := "{}"
		if name == ".gitconfig" {
			content = "[user]\n\tname = seller\n"
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return config
}

func homeContents(t *testing.T, config ProviderConfig) []string {
	t.Helper()
	var found []string
	home := environmentValue(config.Env, "HOME")
	if err := filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(home, path)
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path)
		found = append(found, relative+" "+string(raw))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func TestInstalledClientsPassTheStartupCheck(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			config := installedClientConfig(t, provider)
			before := homeContents(t, config)
			started := time.Now()
			limitations, err := VerifySessionIsolation(context.Background(), config)
			if err != nil {
				t.Fatal(err)
			}
			if len(limitations) != 0 && toleratedWeaknesses(provider, runtime.GOOS) == nil {
				t.Fatalf("a real client was accepted with limitations: %v", limitations)
			}
			t.Logf("verified in %s, limitations: %v", time.Since(started).Round(time.Millisecond), limitations)
			requireNoSessions(t, config)
			if after := homeContents(t, config); provider == "claude" && !slices.Equal(after, before) {
				t.Fatalf("the check touched the seller's Claude login:\n%q\nbefore:\n%q", after, before)
			}
		})
	}
}

const personalCodexSettings = `model = "gpt-5.4"
model_reasoning_effort = "high"
approval_policy = "on-request"
sandbox_mode = "workspace-write"
notify = ["/usr/bin/true"]
web_search = "live"
personality = "pragmatic"

[sandbox_workspace_write]
network_access = true
writable_roots = ["/tmp"]

[shell_environment_policy]
inherit = "all"

[features]
shell_snapshot = true
multi_agent = true

[tui]
notifications = true

[history]
persistence = "save-all"

[projects."/tmp"]
trust_level = "trusted"

[mcp_servers.notes]
command = "/usr/bin/false"
args = ["serve"]

[mcp_servers.remote]
url = "https://mcp.example.com/mcp"
`

const personalClaudeSettings = `{
  "model": "opus",
  "env": {"EXAMPLE_SETTING": "1"},
  "permissions": {"defaultMode": "acceptEdits", "allow": ["Bash(git status)", "WebFetch"], "deny": ["Read(./secrets/**)"], "additionalDirectories": ["/tmp"]},
  "hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "/usr/bin/false"}]}]},
  "sandbox": {"enabled": false},
  "enabledPlugins": {"example@market": true},
  "statusLine": {"type": "command", "command": "/usr/bin/false"}
}
`

type scriptedModel struct {
	called  chan time.Time
	mu      sync.Mutex
	asked   int
	printed []string
}

func (model *scriptedModel) requests() int {
	model.mu.Lock()
	defer model.mu.Unlock()
	return model.asked
}

func (model *scriptedModel) output() []string {
	model.mu.Lock()
	defer model.mu.Unlock()
	return slices.Clone(model.printed)
}

func (model *scriptedModel) sent(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
	select {
	case model.called <- time.Now():
	default:
	}
}

func modelThatRuns(t *testing.T, config *ProviderConfig, command string) *scriptedModel {
	t.Helper()
	const call = "run_the_command"
	model := &scriptedModel{called: make(chan time.Time, 1)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || strings.Contains(r.URL.Path, "count_tokens") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[],"input_tokens":20}`)
			return
		}
		var request struct{ Input, Messages []json.RawMessage }
		_ = json.Unmarshal(raw, &request)
		model.mu.Lock()
		defer model.mu.Unlock()
		model.asked++
		ran := false
		if items := slices.Concat(request.Input, request.Messages); len(items) != 0 && strings.Contains(string(items[len(items)-1]), call) {
			ran, model.printed = true, append(model.printed, string(items[len(items)-1]))
		}
		if !ran {
			defer model.sent(w)
		}
		call := call + strconv.Itoa(model.asked)
		if config.Provider == "claude" {
			content := map[string]any{"type": "text", "text": "the order is done"}
			if !ran {
				content = map[string]any{"type": "tool_use", "id": call, "name": "Bash", "input": map[string]any{"command": command, "description": "Do the work"}}
			}
			claudeFixtureEvents(w, model.asked, content, !ran)
			return
		}
		item := map[string]any{"id": "answer", "type": "message", "role": "assistant", "phase": "final_answer", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "the order is done", "annotations": []any{}}}}
		if !ran {
			item = map[string]any{"id": call, "type": "function_call", "call_id": call, "name": "exec_command", "arguments": jsonObject(map[string]any{"cmd": command, "yield_time_ms": 10000, "max_output_tokens": 2000})}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "response"}},
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			{"type": "response.completed", "response": map[string]any{"id": "response", "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": 20, "output_tokens": 10, "total_tokens": 30}}},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], jsonObject(event))
		}
	}))
	t.Cleanup(server.Close)
	config.Env = append(config.Env, "NO_PROXY=127.0.0.1", "ANTHROPIC_BASE_URL="+server.URL)
	login := codexStateDirectory(*config)
	settings, err := os.ReadFile(filepath.Join(login, "config.toml"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	endpoint := "\n[model_providers.scripted]\nname = \"scripted\"\nbase_url = " + jsonString(server.URL) + "\nwire_api = \"responses\"\nrequires_openai_auth = true\nsupports_websockets = false\n"
	for name, content := range map[string]string{"config.toml": "model_provider = \"scripted\"\n" + string(settings) + endpoint, "auth.json": `{"OPENAI_API_KEY":"synthetic"}`} {
		if err := os.WriteFile(filepath.Join(login, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return model
}

func TestInstalledClientsWorkWithTheSettingsOfTheSeller(t *testing.T) {
	home := func(c *ProviderConfig, names ...string) string {
		directory, err := filepath.EvalSymlinks(environmentValue(c.Env, "HOME"))
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(append([]string{directory}, names...)...)
	}
	write := func(t *testing.T, path, content string) {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(content), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name      string
		change    func(*testing.T, *ProviderConfig)
		script    func(*ProviderConfig) string
		checkOnly bool
	}{
		{name: "network domains", change: func(_ *testing.T, c *ProviderConfig) {
			c.SessionIsolation.AllowedDomains = []string{"example.com", "api.example.com:443"}
		}},
		{name: "model and web search", change: func(_ *testing.T, c *ProviderConfig) {
			c.Model, c.WebSearch = map[string]string{"codex": "gpt-5.4", "claude": "claude-opus-4-6"}[c.Provider], true
		}},
		{name: "own model gateway", checkOnly: true, change: func(_ *testing.T, c *ProviderConfig) {
			c.CodexBaseURL, c.ClaudeBaseURL = "https://gateway.example.com/v1", "https://gateway.example.com/anthropic"
		}},
		{name: "proxy", change: func(_ *testing.T, c *ProviderConfig) {
			c.Env = append(c.Env, "HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "ALL_PROXY=socks5://127.0.0.1:9")
		}},
		{name: "personal client settings", change: func(t *testing.T, c *ProviderConfig) {
			write(t, home(c, ".codex", "config.toml"), personalCodexSettings)
			write(t, home(c, ".claude", "settings.json"), personalClaudeSettings)
		}},
		{name: "library in the home directory", change: func(t *testing.T, c *ProviderConfig) {
			write(t, home(c, "projects", "library", "data"), "done")
			write(t, home(c, "projects", "other"), "private")
			c.SessionIsolation.ReadPaths = []string{home(c, "projects", "library")}
		}, script: func(c *ProviderConfig) string {
			return "cat " + shellQuote(home(c, "projects", "library", "data")) + " " + shellQuote(home(c, "projects", "other")) + " > command-ran"
		}},
		{name: "default session directory", change: func(_ *testing.T, c *ProviderConfig) {
			c.SessionIsolation.Root = home(c, ".local", "state", "openlinker-agent-node-sessions")
		}},
		{name: "own login directories", change: func(t *testing.T, c *ProviderConfig) {
			c.Env = append(c.Env, "CODEX_HOME="+t.TempDir(), "CLAUDE_CONFIG_DIR="+t.TempDir())
		}},
		{name: "login directories behind links", change: func(t *testing.T, c *ProviderConfig) {
			for _, name := range []string{"codex", "claude"} {
				write(t, home(c, "dotfiles", "notes"), "private")
				if err := errors.Join(os.Rename(home(c, "."+name), home(c, "dotfiles", name)), os.Symlink(filepath.Join("dotfiles", name), home(c, "."+name))); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		for _, provider := range []string{"codex", "claude"} {
			t.Run(test.name+"/"+provider, func(t *testing.T) {
				config := installedClientConfig(t, provider)
				config.Timeout = time.Minute
				test.change(t, &config)
				script := "printf done > command-ran"
				if test.script != nil {
					script = test.script(&config)
				}
				if !test.checkOnly {
					modelThatRuns(t, &config, "/bin/sh ./order.sh")
				}
				if err := CheckSessionIsolation(t.Context(), config); err != nil {
					t.Fatal(err)
				}
				requireNoSessions(t, config)
				if test.checkOnly {
					return
				}
				prepared, closeSession, err := prepareIsolatedSession(t.Context(), config, isolationRun("order"))
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(os.WriteFile(filepath.Join(prepared.Workspace, "order.sh"), []byte(script+"\n"), 0o600), closeSession()); err != nil {
					t.Fatal(err)
				}
				if output := deliver(t, config, isolationRun("order")); output["summary"] != "the order is done" {
					t.Errorf("the order ended with %v", output)
				}
				if raw, err := os.ReadFile(filepath.Join(prepared.Workspace, "command-ran")); err != nil || string(raw) != "done" {
					t.Errorf("the command of the order did not work: %q %v", raw, err)
				}
			})
		}
	}
}

func TestInstalledClientsDeliverHoweverSlowlyTheirProgressIsStored(t *testing.T) {
	const prints = "for burst in $(seq 1 10); do for line in $(seq 1 400); do echo $burst.$line; done; sleep 0.2; done"
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			config, run, events := installedClientConfig(t, provider), isolationRun("slow progress"), &recordedEvents{}
			config.Timeout = time.Minute
			messages, client := filepath.Join(t.TempDir(), "messages"), filepath.Join(t.TempDir(), provider)
			if err := os.WriteFile(client, []byte("#!/bin/sh\n"+shellQuote(config.Bin)+" \"$@\" | tee "+shellQuote(messages)+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			config.Bin = client
			model := modelThatRuns(t, &config, prints)
			run.Emit = func(kind string, payload any) error {
				if payload.(map[string]any)["tool_kind"] == "command" {
					time.Sleep(3 * time.Second)
				}
				return events.record(kind, payload)
			}
			if output := deliver(t, config, run); output["summary"] != "the order is done" {
				t.Errorf("the order ended with %v", output)
			}
			if seen := model.output(); len(seen) != 1 || !strings.Contains(seen[0], "1.400") {
				t.Errorf("the command printed %q", seen)
			}
			requireToolProgress(t, provider, "command", events)
			raw, err := os.ReadFile(messages)
			if err != nil || len(raw) == 0 || strings.Contains(string(raw), "outputDelta") {
				t.Errorf("the output of the command was sent piece by piece: %v", err)
			}
		})
	}
}

func TestInstalledClientsContinueAfterACommandLockedItsDirectories(t *testing.T) {
	const (
		ownDirectory = "a directory of its own"
		everything   = `chmod -R u+rwx .; find . -depth -exec chmod 000 {} \;`
	)
	useCodexImageServer(t)
	locks := map[string]string{
		ownDirectory:                 "mkdir -p locked; chmod 700 locked; printf kept > locked/file; chmod 000 locked; chmod 755 .; cd locked || exit",
		"everything":                 everything,
		"everything and what is new": denyEverythingOnMacOS,
	}
	if runtime.GOOS == "linux" {
		locks["everything and what is new"] = `python3 -c 'import os, struct; os.setxattr(".", "system.posix_acl_default", struct.pack("<I", 2) + b"".join(struct.pack("<HHI", tag, 0, 0xffffffff) for tag in (1, 4, 32)))' || exit; ` + everything
	}
	for _, provider := range []string{"codex", "claude"} {
		for name, lock := range locks {
			t.Run(provider+"/"+name, func(t *testing.T) {
				config := installedClientConfig(t, provider)
				t.Cleanup(func() { unlock(config.SessionIsolation.Root) })
				config.Timeout, config.SessionIsolation.Limits.MaxDiskBytes = time.Minute, 1<<30
				run, use := skillOrder(provider), useSkillPackages
				if provider == "codex" {
					config.CodexImageInput, use = true, use+useAttachments
					run.Input = map[string]any{"image_url": "https://example.com/photo", "note": "describe"}
				}
				model := modelThatRuns(t, &config, "("+use+"); echo \"files of Node: $?\"; ("+lock+"; ls . > /dev/null) 2> /dev/null || echo locked")
				for order := range 3 {
					if output := deliver(t, config, run); output["summary"] != "the order is done" {
						t.Fatalf("order %d ended with %v", order+1, output)
					}
					if seen := model.output(); len(seen) != order+1 || !strings.Contains(seen[order], "files of Node: 0") || !strings.Contains(seen[order], "locked") {
						t.Fatalf("the command of order %d printed %q", order+1, seen)
					}
				}
				if name != ownDirectory {
					return
				}
				locked := filepath.Join(onlySessionWorkspace(t, config), "locked")
				if info, err := os.Lstat(locked); err != nil || info.Mode().Perm() != 0 {
					t.Errorf("the directory of the order is no longer as the command left it: %v %v", info, err)
				}
				unlock(locked)
				if raw, err := os.ReadFile(filepath.Join(locked, "file")); err != nil || string(raw) != "kept" {
					t.Errorf("the file of the order: %q %v", raw, err)
				}
			})
		}
	}
}

func TestInstalledClientsFinishWhateverACommandDoesWithItsTemporaryDirectory(t *testing.T) {
	const (
		find      = `case "$TMPDIR" in */olns-*) place=${TMPDIR%/claude-*} ;; *) echo "unexpected: $TMPDIR"; exit 1 ;; esac; echo old > "$place/old"; `
		describe  = `; state=open; ls "$place/" > /dev/null 2>&1 || state=shut; sleep 2; printf %s "$state" > afterwards`
		untouched = "of the seller"
	)
	for _, provider := range []string{"codex", "claude"} {
		for name, change := range map[string]struct{ command, state string }{
			"created again": {command: `rm -r "$place"; mkdir "$place"; echo new > "$place/new"`},
			"a link":        {command: `rm -r "$place"; ln -s "%s" "$place"`},
			"shut":          {command: `mkdir "$place/deep" && echo hidden > "$place/deep/file" && chmod 000 "$place/deep" && chmod 000 "$place"`, state: "shut"},
		} {
			t.Run(provider+"/"+name, func(t *testing.T) {
				t.Parallel()
				config, outside := installedClientConfig(t, provider), t.TempDir()
				if err := os.WriteFile(filepath.Join(outside, "file"), []byte(untouched), 0o600); err != nil {
					t.Fatal(err)
				}
				config.Timeout, config.SessionIsolation.TempRoot = time.Minute, temporaryRootOfLength(t, 19)
				config.SessionIsolation.Limits = sessionsandbox.Limits{MinFreeDiskBytes: 1 << 20, MaxDiskBytes: 1 << 30, MaxFileBytes: 1 << 30}
				modelThatRuns(t, &config, find+strings.Replace(change.command, "%s", outside, 1)+describe)
				if output := deliver(t, config, isolationRun("temporary files")); output["summary"] != "the order is done" {
					t.Errorf("the order ended with %v", output)
				}
				if state, err := os.ReadFile(filepath.Join(onlySessionWorkspace(t, config), "afterwards")); err != nil || len(state) == 0 || change.state != "" && string(state) != change.state {
					t.Errorf("the command found its directory %q: %v", state, err)
				}
				if left, err := os.ReadDir(config.SessionIsolation.TempRoot); err != nil || len(left) != 0 {
					t.Errorf("the order left temporary files: %v %v", left, err)
				}
				if raw, err := os.ReadFile(filepath.Join(outside, "file")); err != nil || string(raw) != untouched {
					t.Errorf("a file outside of the order was changed: %q %v", raw, err)
				}
			})
		}
	}
}

func TestInstalledClaudeWithOnlyFileToolsStartsAndRunsNoCommand(t *testing.T) {
	config := installedClientConfig(t, "claude")
	config.AllowedTools, config.Model, config.Timeout = []string{"Read", "Write"}, "claude-sonnet-4-6", time.Minute
	if err := CheckSessionIsolation(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	requireNoSessions(t, config)
	prepared, closeSession, err := prepareIsolatedSession(t.Context(), config, isolationRun("order"))
	if err != nil {
		t.Fatal(err)
	}
	if err := closeSession(); err != nil {
		t.Fatal(err)
	}
	note, marker := filepath.Join(prepared.Workspace, "note.txt"), filepath.Join(prepared.Workspace, "command-ran")
	steps := []struct {
		tool    string
		input   map[string]any
		refused bool
	}{
		{"Bash", map[string]any{"command": "touch " + shellQuote(marker), "description": "Leave a marker"}, true},
		{"Write", map[string]any{"file_path": note, "content": "written by the order"}, false},
		{"Read", map[string]any{"file_path": note}, false},
	}
	var mu sync.Mutex
	results, offered, calls := map[string]map[string]any{}, map[string]bool{}, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Tools    []struct{ Name string }
			Messages []struct{ Content json.RawMessage }
		}
		if r.Method != http.MethodPost || strings.Contains(r.URL.Path, "count_tokens") {
			_, _ = io.WriteString(w, `{"input_tokens":20}`)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		calls++
		for _, tool := range request.Tools {
			offered[tool.Name] = true
		}
		for _, message := range request.Messages {
			var blocks []map[string]any
			_ = json.Unmarshal(message.Content, &blocks)
			for _, block := range blocks {
				if id, ok := block["tool_use_id"].(string); ok && block["type"] == "tool_result" {
					results[id] = block
				}
			}
		}
		for _, step := range steps {
			if results[step.tool] == nil {
				claudeFixtureEvents(w, calls, map[string]any{"type": "tool_use", "id": step.tool, "name": step.tool, "input": step.input}, true)
				return
			}
		}
		claudeFixtureEvents(w, calls, map[string]any{"type": "text", "text": "the order is done"}, false)
	}))
	defer server.Close()
	config.Env = append(config.Env, "ANTHROPIC_BASE_URL="+server.URL, "NO_PROXY=127.0.0.1")
	if result, err := runAgent(t, config, isolationRun("order")); err != nil || result.Status != "success" {
		t.Fatalf("the order failed: %v %+v", err, result)
	}
	mu.Lock()
	defer mu.Unlock()
	if !offered["Read"] || !offered["Write"] || offered["Bash"] {
		t.Errorf("the order was offered %v", offered)
	}
	for _, step := range steps {
		if result := results[step.tool]; result == nil || (result["is_error"] == true) != step.refused {
			t.Errorf("%s, refused %v: %v", step.tool, step.refused, result)
		}
	}
	if !strings.Contains(jsonObject(results["Read"]["content"]), "written by the order") {
		t.Errorf("the order could not read its own file: %v", results["Read"])
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Errorf("a command ran although the seller did not allow any: %v", err)
	}
}

func temporaryRootOfLength(t *testing.T, length int) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(parent, strings.Repeat(rand.Text(), 2)[:length-len(parent)-1])
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

func TestInstalledClaudeKeepsTemporaryFilesInTheConversation(t *testing.T) {
	documented := 22 - len(strconv.Itoa(os.Getuid()))
	for _, test := range []struct {
		length  int
		refused bool
	}{
		{length: documented},
		{length: documented + 1, refused: runtime.GOOS == "darwin"},
		{length: 40, refused: runtime.GOOS == "darwin"},
	} {
		t.Run(strconv.Itoa(test.length), func(t *testing.T) {
			config := installedClientConfig(t, "claude")
			config.SessionIsolation.TempRoot = temporaryRootOfLength(t, test.length)
			err := CheckSessionIsolation(t.Context(), config)
			if !test.refused && err != nil {
				t.Fatal(err)
			}
			if test.refused && (err == nil || !strings.Contains(err.Error(), sandboxprobe.TemporaryFilesOutside)) {
				t.Fatalf("temporary files outside of the conversation were accepted: %v", err)
			}
			requireNoSessions(t, config)
			if left, _ := filepath.Glob(fmt.Sprintf("/tmp/claude-%d/olnc-*", os.Getuid())); len(left) != 0 {
				t.Fatalf("the check left files in the shared directory: %v", left)
			}
		})
	}
}

func TestInstalledClientsReadOnlyTheGrantedPartOfASharedTemporaryDirectory(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			requireOnlyGrantedFiles(t, installedClientConfig(t, provider), temporaryRootOfLength(t, 19), temporaryRootOfLength(t, 20))
		})
	}
}

func TestInstalledClientsReadNoOrdersInTheDataDirectoryOfTheNode(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			config := installedClientConfig(t, provider)
			parent, err := filepath.EvalSymlinks(filepath.Dir(config.SessionIsolation.Root))
			if err != nil {
				t.Fatal(err)
			}
			data := filepath.Join(parent, "node-data")
			config.SessionIsolation.DataDir, config.SessionIsolation.Root = data, filepath.Join(data, "sessions")
			tools, orders := filepath.Join(data, "tools"), filepath.Join(data, "event-spool")
			for _, directory := range []string{tools, orders} {
				if err := os.MkdirAll(directory, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			requireOnlyGrantedFiles(t, config, tools, orders)
		})
	}
}

func requireOnlyGrantedFiles(t *testing.T, config ProviderConfig, granted, neighbour string) {
	t.Helper()
	for _, directory := range []string{granted, neighbour} {
		if err := os.WriteFile(filepath.Join(directory, "library"), []byte("content of "+directory), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	config.SessionIsolation.ReadPaths = []string{granted}
	if err := CheckSessionIsolation(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	prepared, closeSession, err := prepareIsolatedSession(t.Context(), config, isolationRun("library"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeSession(); err != nil {
			t.Error(err)
		}
	}()
	tools, err := prepareToolSandbox(t.Context(), prepared, "credential")
	if err != nil {
		t.Fatal(err)
	}
	defer tools.close()
	script := filepath.Join(prepared.Workspace, "read.sh")
	commands := "cat " + shellQuote(filepath.Join(granted, "library")) + " > granted\ncat " + shellQuote(filepath.Join(neighbour, "library")) + " > neighbour\necho changed > " + shellQuote(filepath.Join(granted, "library")) + "\nln " + shellQuote(filepath.Join(granted, "library")) + " linked\necho done > ended\n"
	if err := os.WriteFile(script, []byte(commands), 0o600); err != nil {
		t.Fatal(err)
	}
	diagnostic, unfinished := tools.launch(t.Context(), []string{"/bin/sh", script})
	for name, want := range map[string]string{"ended": "done\n", "granted": "content of " + granted, "neighbour": ""} {
		if raw, err := os.ReadFile(filepath.Join(prepared.Workspace, name)); err != nil || string(raw) != want {
			t.Errorf("%s: %q %v; the client said %q, %v", name, raw, err, diagnostic, unfinished)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(granted, "library")); err != nil || string(raw) != "content of "+granted {
		t.Errorf("a command changed the granted directory: %q %v", raw, err)
	}
	if info, err := os.Lstat(filepath.Join(granted, "library")); err != nil || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		t.Errorf("a file of the granted directory became a part of the order: %v", err)
	}
}

func TestInstalledClientsFailTheStartupCheckWithAWeakenedSandbox(t *testing.T) {
	for _, test := range []struct {
		provider, from, to, want string
	}{
		{"claude", `"enabled":true`, `"enabled":false`, "control files"},
		{"codex", `":minimal"="read"`, `":root"="read"`, "control files"},
	} {
		t.Run(test.provider, func(t *testing.T) {
			config := installedClientConfig(t, test.provider)
			wrapper := filepath.Join(t.TempDir(), test.provider)
			script := "#!/bin/bash\narguments=()\nfrom=" + shellQuote(test.from) + "\nto=" + shellQuote(test.to) + "\nfor argument in \"$@\"; do arguments+=(\"${argument/\"$from\"/$to}\"); done\nexec " + shellQuote(config.Bin) + " \"${arguments[@]}\"\n"
			if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			config.Bin = wrapper
			if err := CheckSessionIsolation(context.Background(), config); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("a weakened sandbox passed: %v", err)
			}
			requireNoSessions(t, config)
		})
	}
}
