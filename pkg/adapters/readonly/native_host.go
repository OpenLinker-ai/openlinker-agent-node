package readonly

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/wirejson"
)

type nativeOutput struct{ bytes.Buffer }

func (b *nativeOutput) Write(p []byte) (int, error) {
	if len(p)+b.Len() > 2<<20 {
		return 0, errModel
	}
	return b.Buffer.Write(p)
}

func (b *nativeOutput) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{b}, src)
}

type nativeExchange struct {
	client                        *Client
	ctx                           context.Context
	limit                         int
	payload                       completion
	check                         bool
	dir, addr, capability, prompt string
	mu                            sync.Mutex
	hits                          int
	err                           error
	answer                        string
}

func refuseNative(w http.ResponseWriter, status int) {
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(status)
}

func (e *nativeExchange) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hits++
	if e.hits != 1 {
		if e.err == nil {
			e.err = errRequest
		}
		refuseNative(w, http.StatusForbidden)
		return
	}
	e.err = errRequest
	n := e.client.config.Native
	allowed := r.Host == e.addr && r.Method == http.MethodPost && r.URL.RawPath == "" && r.Header.Get("Content-Encoding") == "" && r.ContentLength <= 1<<20
	if n.Provider == "codex" {
		allowed = allowed && r.URL.Path == "/v1/responses" && r.URL.RawQuery == "" && r.Header.Get("Authorization") == "Bearer "+e.capability
	} else {
		allowed = allowed && r.URL.Path == "/v1/messages" && (r.URL.RawQuery == "" || r.URL.RawQuery == "beta=true") && r.Header.Get("X-Api-Key") == e.capability
	}
	if !allowed || e.ctx.Err() != nil {
		refuseNative(w, http.StatusForbidden)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		refuseNative(w, http.StatusBadRequest)
		return
	}
	scope := e.dir
	if runtime.GOOS == "linux" {
		scope = "/isolated"
	}
	directives, err := nativeDirectives(e.client.config, data, e.prompt, scope)
	if err != nil || !n.current() {
		refuseNative(w, http.StatusForbidden)
		return
	}
	answer := "isolated-" + e.capability[:24]
	if !e.check {
		route, body, err := nativePayload(e.client.config, e.payload, directives, e.prompt)
		if err != nil {
			refuseNative(w, http.StatusBadRequest)
			return
		}
		request, cancel := context.WithCancel(e.ctx)
		defer cancel()
		detach := context.AfterFunc(r.Context(), cancel)
		defer detach()
		raw, err := e.client.exchange(request, http.MethodPost, route, body, 1<<20)
		if err != nil {
			e.err = err
			refuseNative(w, http.StatusBadRequest)
			return
		}
		answer, err = nativeAnswer(n.Provider, e.client.config.Model, raw, e.limit)
		if err != nil || e.ctx.Err() != nil {
			e.err = errModel
			refuseNative(w, http.StatusBadRequest)
			return
		}
	}
	if !n.current() {
		refuseNative(w, http.StatusForbidden)
		return
	}
	if streamNativeText(w, n.Provider, e.client.config.Model, answer) != nil {
		e.err = errModel
		return
	}
	e.answer = answer
	e.err = nil
}

func (c *Client) probeNative(ctx context.Context) error {
	_, err := c.launchNative(ctx, completion{}, 0, true)
	return err
}

func (c *Client) nativeTurn(ctx context.Context, payload completion, limit int) (string, error) {
	return c.launchNative(ctx, payload, limit, false)
}

func (c *Client) launchNative(parent context.Context, payload completion, limit int, check bool) (answer string, failure error) {
	if parent.Err() != nil || c.binding == "" || !c.config.Native.current() {
		return "", errRequest
	}
	ctx, cancel := context.WithTimeout(parent, 130*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "ol-v6-")
	if err != nil {
		return "", errConfig
	}
	held, err := holdFolder(dir)
	defer func() {
		if os.RemoveAll(dir) != nil {
			answer = ""
			if failure == nil {
				failure = errConfig
			}
		}
		if held != nil {
			held.Close()
		}
	}()
	if err != nil {
		return "", errConfig
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil || !filepath.IsAbs(root) {
		return "", errConfig
	}
	temp := filepath.Join(root, "isolated")
	for _, d := range []string{"", "home", "tool", "claude", "tmp", "work"} {
		if os.Mkdir(filepath.Join(temp, d), 0700) != nil {
			return "", errConfig
		}
	}
	listener, address, err := nativeBridge(temp)
	if err != nil {
		return "", errConfig
	}
	defer listener.Close()
	key := make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		return "", errConfig
	}
	turn := &nativeExchange{client: c, ctx: ctx, dir: temp, addr: address, limit: limit, payload: payload, check: check, capability: hex.EncodeToString(key)}
	turn.prompt = "OpenLinker isolated runtime startup check"
	if !check {
		turn.prompt, err = nativePrompt(c.config.Native.Provider, payload)
		if err != nil {
			return "", err
		}
	}
	command, err := turn.command(ctx)
	if err != nil {
		return "", err
	}
	server := &http.Server{Handler: turn, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10}
	server.SetKeepAlivesEnabled(false)
	stop := make(chan struct{})
	go func() { defer close(stop); _ = server.Serve(listener) }()
	var out nativeOutput
	command.Stdin = strings.NewReader(turn.prompt)
	command.Stdout = &out
	command.Stderr = io.Discard
	providerprocess.Configure(command)
	err = command.Run()
	cancel()
	server.Close()
	<-stop
	turn.mu.Lock()
	defer turn.mu.Unlock()
	if turn.err != nil {
		return "", turn.err
	}
	if err != nil || turn.hits != 1 || turn.answer == "" || !nativeTerminal(c.config.Native.Provider, out.Bytes(), turn.answer) || parent.Err() != nil || !c.config.Native.current() {
		return "", errModel
	}
	return turn.answer, nil
}

func nativeTerminal(provider string, raw []byte, expected string) bool {
	if len(raw) == 0 || expected == "" {
		return false
	}
	count := 0
	completed := false
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}) {
		var result nativeObject
		if !wirejson.Valid(line) || json.Unmarshal(line, &result) != nil {
			return false
		}
		if provider == "claude" {
			text, _ := result["result"].(string)
			if result["type"] != "result" || result["subtype"] != "success" || result["is_error"] != false || result["stop_reason"] != "end_turn" || strings.TrimSpace(text) != strings.TrimSpace(expected) {
				return false
			}
			count++
			completed = true
			continue
		}
		switch result["type"] {
		case "item.completed":
			item, _ := result["item"].(nativeObject)
			if item["type"] == "error" && count == 0 {
				continue
			}
			text, _ := item["text"].(string)
			if item["type"] != "agent_message" || strings.TrimSpace(text) != strings.TrimSpace(expected) || completed {
				return false
			}
			count++
		case "turn.completed":
			if completed || count != 1 {
				return false
			}
			completed = true
		case "thread.started", "turn.started":
		default:
			return false
		}
	}
	return count == 1 && completed
}

func (e *nativeExchange) command(ctx context.Context) (*exec.Cmd, error) {
	cfg := e.client.config
	n := cfg.Native
	root := e.dir
	if runtime.GOOS == "linux" {
		root = "/isolated"
	}
	endpoint := "http://" + e.addr
	env := []string{"HOME=" + root + "/home", "CODEX_HOME=" + root + "/tool", "CLAUDE_CONFIG_DIR=" + root + "/claude", "TMPDIR=" + root + "/tmp", "TMP=" + root + "/tmp", "TEMP=" + root + "/tmp", "LANG=en_US.UTF-8", "PATH=/usr/bin:/bin", "NO_PROXY=*", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_TMPDIR=" + root + "/tmp", "DISABLE_AUTOUPDATER=1", "DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1"}
	var args []string
	if n.Provider == "codex" {
		env = append(env, "CODEX_API_KEY="+e.capability)
		text, _ := json.Marshal(n.Instructions)
		conf := "developer_instructions = " + string(text) + "\nproject_doc_max_bytes=0\n"
		if os.WriteFile(filepath.Join(e.dir, "tool", "config.toml"), []byte(conf), 0600) != nil {
			return nil, errConfig
		}
		args = []string{"exec", "--json", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "--no-read-memories", "--no-subagents", "--web-search", "disabled", "--model", cfg.Model}
		for _, opt := range []string{`model_provider="isolated"`, `model_providers.isolated.name="isolated"`, `model_providers.isolated.base_url="` + endpoint + `/v1"`, `model_providers.isolated.env_key="CODEX_API_KEY"`, `model_providers.isolated.wire_api="responses"`, "model_providers.isolated.supports_websockets=false", "model_providers.isolated.request_max_retries=0", "model_providers.isolated.stream_max_retries=0", "features.shell_tool=false", "features.multi_agent=false", "features.memories=false", "features.apps=false", "features.hooks=false", "features.plugins=false", "features.goals=false", "features.image_generation=false", `history.persistence="none"`, "analytics.enabled=false", "feedback.enabled=false"} {
			args = append(args, "-c", opt)
		}
		args = append(args, "-")
	} else {
		env = append(env, "ANTHROPIC_API_KEY="+e.capability, "ANTHROPIC_BASE_URL="+endpoint)
		if os.WriteFile(filepath.Join(e.dir, "work", "CLAUDE.md"), []byte(n.Instructions), 0600) != nil {
			return nil, errConfig
		}
		args = []string{"--print", "--bare", "--exclude-dynamic-system-prompt-sections", "--model", cfg.Model, "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "", "--disable-slash-commands", "--no-session-persistence", "--permission-mode", "dontAsk", "--append-system-prompt-file", root + "/work/CLAUDE.md", "--output-format", "json", "--max-turns", "1"}
	}
	exe, err := filepath.EvalSymlinks(n.Executable)
	if err != nil {
		return nil, errConfig
	}
	_, port, err := net.SplitHostPort(e.addr)
	if err != nil {
		return nil, errConfig
	}
	command, err := nativeSandbox(ctx, exe, n.Provider, e.dir, port, args)
	if err != nil {
		return nil, errConfig
	}
	command.Dir = filepath.Join(e.dir, "work")
	command.Env = env
	return command, nil
}
