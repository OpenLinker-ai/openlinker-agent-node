package adapters

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexrpc"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/codexturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/sandboxprobe"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

var sessionIsolationCheckLimit = 60 * time.Second

var errStopBeforeThread = errors.New("stop before the first thread")

func toleratedWeaknesses(provider, system string) []string {
	if provider == "codex" && system == "darwin" {
		return []string{sandboxprobe.ProgramsVisible, sandboxprobe.ProgramsUnchecked, sandboxprobe.ServicesVisible}
	}
	return nil
}

func enforceToolSandbox(ctx context.Context, c ProviderConfig) (limitations []string, err error) {
	nonce, err := randomHex()
	if err != nil {
		return nil, err
	}
	own, err := sessionsandbox.OpenClient(ctx, c.SessionIsolation, sessionsandbox.Scope("sandbox-check", c.Provider, nonce))
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, own.Discard()) }()
	peer, err := sessionsandbox.OpenClient(ctx, c.SessionIsolation, sessionsandbox.Scope("sandbox-check-peer", c.Provider, nonce))
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, peer.Discard()) }()
	c.sandbox, c.Workspace, c.SessionStore = own, own.Workspace(), own.Store()
	tools, err := prepareToolSandbox(ctx, c, nonce)
	if err != nil {
		return nil, err
	}
	defer tools.close()
	account := hostEnvironment(c)
	probe, err := sandboxprobe.Prepare(ctx, sandboxprobe.Target{
		Workspace: own.Workspace(), Writable: []string{own.Temp(), own.ToolHome()}, Temporary: own.Temp(),
		Secrets: append([]sandboxprobe.Secret{
			{Directory: filepath.Dir(own.Store()), Exposure: "the control files of its own conversation"},
			{Directory: peer.Workspace(), Exposure: "the files of another conversation"},
			{Directory: peer.Temp(), Exposure: "the temporary files of another conversation"},
		}, sharedTemporaryDirectories()...),
		Home: environmentValue(account, "HOME"), Private: slices.Concat(privatePlaces(c, account), tools.private), Granted: tools.granted, Credential: nonce,
		Accepted: toleratedWeaknesses(c.Provider, runtime.GOOS), Recognized: own.RecognizesProcesses,
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, probe.Close()) }()
	diagnostic, unfinished := tools.launch(ctx, probe.Command())
	if err := probe.Check(own.StopProcesses); err != nil {
		if errors.Is(err, sandboxprobe.ErrIncomplete) && ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}
		if errors.Is(err, sandboxprobe.ErrIncomplete) && diagnostic != "" {
			return nil, fmt.Errorf("%s: %w; %s", clientName(c), err, boundedText(diagnostic, 700, ""))
		}
		return nil, fmt.Errorf("%s: %w", clientName(c), err)
	}
	if unfinished != nil {
		return nil, fmt.Errorf("%s did not end properly after the tool sandbox check: %w", clientName(c), unfinished)
	}
	limitations = probe.Accepted()
	if slices.Contains(limitations, sandboxprobe.ProgramsVisible) {
		limitations = append(limitations, proxyPasswords(c.Env)...)
	}
	return limitations, tools.confirm(ctx)
}

func privatePlaces(c ProviderConfig, environment []string) []string {
	places := slices.Concat(nativeHostPaths(environment), c.SessionIsolation.PrivatePaths)
	if c.SessionIsolation.DataDir != "" {
		places = append(places, c.SessionIsolation.DataDir)
	}
	return places
}

func proxyPasswords(environment []string) []string {
	var visible []string
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		if strings.Contains(environmentValue(environment, name), "@") {
			visible = append(visible, "a command can read the password in "+name)
		}
	}
	return visible
}

type toolSandbox struct {
	granted func() []string
	private []string
	launch  func(ctx context.Context, command []string) (diagnostic string, unfinished error)
	confirm func(ctx context.Context) error
	close   func()
}

func prepareToolSandbox(ctx context.Context, c ProviderConfig, credential string) (toolSandbox, error) {
	if c.Provider == "acp" {
		agent, err := prepareAgent(c, c.Workspace, credential, refuseModelRequests)
		if err != nil {
			return toolSandbox{}, err
		}
		return toolSandbox{granted: agent.granted, launch: agent.launchCheck, confirm: agent.opensSession, close: agent.close}, nil
	}
	if err := refuseWithheldCodexKeys(ctx, c); err != nil {
		return toolSandbox{}, err
	}
	extra, err := codexSandboxReadPaths(ctx, c)
	if err != nil {
		return toolSandbox{}, err
	}
	c.runtimeReadPaths = extra
	if c.toolPolicy, err = newNativeToolPolicy(c, c.sandbox); err != nil {
		return toolSandbox{}, err
	}
	launch, private := launchCodexCheck, []string{codexProxyDirectory(c)}
	if c.Provider == "claude" {
		launch, private = launchClaudeCheck, nil
	}
	return toolSandbox{
		granted: func() []string { return slices.Concat(c.toolPolicy.commandReadRoots, clientRuntimePaths(c)) },
		private: private,
		launch: func(ctx context.Context, command []string) (string, error) {
			return launch(ctx, c, command, credential)
		},
		confirm: func(context.Context) error { return nil },
		close:   func() {},
	}, nil
}

func (agent *preparedAgent) launchCheck(ctx context.Context, command []string) (string, error) {
	output, runErr, cleanupErr := agent.run(ctx, command[0], command[1:]...)
	return checkOutcome(ctx, output, runErr, cleanupErr)
}

func checkOutcome(ctx context.Context, output string, runErr, cleanupErr error) (diagnostic string, unfinished error) {
	if err := errors.Join(runErr, cleanupErr); err != nil {
		output += "\n" + err.Error()
	}
	if diagnostic = strings.TrimSpace(output); diagnostic != "" {
		diagnostic = "the client reported: " + diagnostic
	}
	return diagnostic, errors.Join(cleanupErr, ctx.Err())
}

func clientName(c ProviderConfig) string {
	if c.Provider == "acp" {
		return c.ACPAgent.Name
	}
	return c.Provider
}

func randomHex() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func environmentValue(environment []string, name string) string {
	value := ""
	for _, entry := range environment {
		if found, ok := strings.CutPrefix(entry, name+"="); ok {
			value = found
		}
	}
	return value
}

func replaceEnvironment(environment []string, values map[string]string) []string {
	result := make([]string, 0, len(environment)+len(values))
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		if _, replaced := values[name]; !replaced {
			result = append(result, entry)
		}
	}
	return append(result, environmentMap(values)...)
}

func sharedTemporaryDirectories() []sandboxprobe.Secret {
	var secrets []sandboxprobe.Secret
	var known []string
	for _, directory := range []string{"/tmp", "/var/tmp", os.TempDir()} {
		resolved, err := filepath.EvalSymlinks(directory)
		if err != nil || slices.Contains(known, resolved) {
			continue
		}
		known = append(known, resolved)
		secrets = append(secrets, sandboxprobe.Secret{Directory: resolved, Exposure: "shared temporary files in " + directory, Shared: true})
	}
	return secrets
}

func codexStateDirectory(c ProviderConfig) string {
	if home := environmentValue(c.Env, "CODEX_HOME"); home != "" {
		return home
	}
	return filepath.Join(environmentValue(c.Env, "HOME"), ".codex")
}

func codexProxyDirectory(c ProviderConfig) string {
	return filepath.Join(codexStateDirectory(c), "proxy")
}

func clientRuntimePaths(c ProviderConfig) []string {
	if c.Provider != "codex" {
		return nil
	}
	paths := []string{filepath.Join(codexStateDirectory(c), "tmp")}
	entries, _ := os.ReadDir(codexProxyDirectory(c))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "ca-bundle-") && strings.HasSuffix(entry.Name(), ".pem") {
			paths = append(paths, filepath.Join(codexProxyDirectory(c), entry.Name()))
		}
	}
	return paths
}

func resolveClient(bin string) (string, error) {
	path, err := exec.LookPath(bin)
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err == nil {
		path, err = filepath.Abs(path)
	}
	if err != nil {
		return "", errors.New("the installed client is no longer available")
	}
	return path, nil
}

func clientBinary(c ProviderConfig) string {
	if bin := strings.TrimSpace(c.Bin); bin != "" {
		return bin
	}
	if c.Provider == "acp" {
		return c.ACPAgent.Command
	}
	return c.Provider
}

func askCodex(ctx context.Context, c ProviderConfig, question func(context.Context, *codexrpc.Client) error) error {
	policy, err := newNativeToolPolicy(c, c.sandbox)
	if err != nil {
		return err
	}
	c.toolPolicy = policy
	_, _, err = codexturn.Run(ctx, codexturn.Config{
		Prepare: func(processCtx context.Context) (codexturn.PreparedCommand, error) {
			return isolatedCodex(processCtx, c, clientBinary(c), c.Workspace, "workspace-write")
		},
		BeforeThread: func(ctx context.Context, client *codexrpc.Client) error {
			if err := question(ctx, client); err != nil {
				return err
			}
			return errStopBeforeThread
		},
	})
	if !errors.Is(err, errStopBeforeThread) || IsCleanupFailure(err) {
		return fmt.Errorf("Codex could not start its app-server for the tool sandbox check: %w", err)
	}
	return nil
}

func refuseWithheldCodexKeys(ctx context.Context, c ProviderConfig) error {
	if len(c.withheldKeys) == 0 {
		return nil
	}
	var settings struct {
		Config struct {
			Provider  string `json:"model_provider"`
			Providers map[string]struct {
				Key     string            `json:"env_key"`
				Headers map[string]string `json:"env_http_headers"`
			} `json:"model_providers"`
		} `json:"config"`
	}
	if err := askCodex(ctx, c, func(ctx context.Context, client *codexrpc.Client) error {
		return client.Call(ctx, "config/read", map[string]any{"includeLayers": false, "cwd": c.Workspace}, &settings)
	}); err != nil {
		return err
	}
	provider := settings.Config.Providers[settings.Config.Provider]
	needed := append(slices.Collect(maps.Values(provider.Headers)), provider.Key)
	for _, name := range c.withheldKeys {
		if slices.Contains(needed, name) {
			return fmt.Errorf("Codex is configured to read a model key from the variable %s (model provider %q). On macOS every task could read that variable, so native session isolation does not pass it on. "+
				"Sign in with `codex login --with-api-key`, give that provider an auth command in Codex's config.toml, or set OPENLINKER_AGENT_NODE_CODEX_BASE_URL together with CODEX_API_KEY for the Node", name, settings.Config.Provider)
		}
	}
	return nil
}

func codexSandboxReadPaths(ctx context.Context, c ProviderConfig) ([]string, error) {
	if c.Provider != "codex" || runtime.GOOS != "linux" {
		return nil, nil
	}
	policy, err := newNativeToolPolicy(c, c.sandbox)
	if err != nil {
		return nil, err
	}
	overrides := map[string]json.RawMessage{}
	if err := askCodex(ctx, c, func(context.Context, *codexrpc.Client) error {
		return codexRuntimeFileGrants(c.Env, policy.codexFilesystem, overrides)
	}); err != nil {
		return nil, err
	}
	granted := map[string]string{}
	if err := json.Unmarshal(overrides["permissions.openlinker_session.filesystem"], &granted); err != nil {
		return nil, err
	}
	var paths []string
	for path := range granted {
		if info, err := os.Stat(path); policy.codexFilesystem[path] == "" && err == nil && info.Mode().IsRegular() {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func launchCodexCheck(ctx context.Context, c ProviderConfig, command []string, credential string) (string, error) {
	credentials := map[string]string{}
	for _, name := range codexKeyVariables(runtime.GOOS, c.CodexBaseURL != "") {
		credentials[name] = credential
	}
	c.Env = replaceEnvironment(c.Env, credentials)
	arguments := append(slices.Clone(c.toolPolicy.codex), "sandbox", "-P", "openlinker_session", "-C", c.Workspace, "--")
	return runCheckCommand(ctx, c, append(arguments, command...), nil)
}

func launchClaudeCheck(ctx context.Context, c ProviderConfig, command []string, credential string) (string, error) {
	script, err := filepath.Rel(c.Workspace, command[len(command)-1])
	if err != nil {
		return err.Error(), nil
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "cannot listen on the loopback interface", nil
	}
	model := &claudeCheckModel{command: command[0] + " ./" + script}
	server := &http.Server{Handler: model, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	home := filepath.Join(filepath.Dir(c.SessionStore), "check-home")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		return "cannot prepare a private login directory", nil
	}
	c.Env = environmentMap(map[string]string{
		"PATH": environmentValue(c.Env, "PATH"), "HOME": home, "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
		"ANTHROPIC_BASE_URL": "http://" + listener.Addr().String(), "ANTHROPIC_API_KEY": credential,
		"NO_PROXY": "127.0.0.1", "LANG": "C", "LC_ALL": "C",
	})
	c.Model, c.AllowedTools = "", appendUniqueString(slices.Clone(c.AllowedTools), "Bash")
	diagnostic, unfinished := runCheckCommand(ctx, c, claudeArguments(c, "default", ""), strings.NewReader("Run the tool sandbox check."))
	if !model.asked.Load() {
		diagnostic = strings.TrimSuffix("it never used the model service of the check, which can happen when managed settings of this computer choose its login or model service; "+diagnostic, "; ")
	}
	return diagnostic, unfinished
}

func runCheckCommand(ctx context.Context, c ProviderConfig, arguments []string, input io.Reader) (string, error) {
	command := nativeHostCommand(ctx, c, clientBinary(c), arguments)
	output := &outputTail{}
	command.Stdin, command.Stdout, command.Stderr = input, output, output
	runErr, cleanupErr := runClient(command, c)
	return checkOutcome(ctx, output.String(), runErr, cleanupErr)
}

type claudeCheckModel struct {
	command string
	asked   atomic.Bool
}

func (model *claudeCheckModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil || r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/messages") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":1,"data":[]}`)
		return
	}
	model.asked.Store(true)
	var request struct {
		Stream bool `json:"stream"`
		Tools  []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(raw, &request)
	offered := slices.ContainsFunc(request.Tools, func(tool struct {
		Name string `json:"name"`
	}) bool {
		return tool.Name == "Bash"
	})
	block := map[string]any{"type": "text", "text": "The check is complete."}
	stop := "end_turn"
	if offered && !strings.Contains(string(raw), `"tool_result"`) {
		block = map[string]any{"type": "tool_use", "id": "toolu_openlinker_check", "name": "Bash", "input": map[string]any{"command": model.command, "description": "Check the tool sandbox"}}
		stop = "tool_use"
	}
	message := map[string]any{"id": "msg_openlinker_check", "type": "message", "role": "assistant", "model": "openlinker-check", "stop_reason": stop, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1}}
	if !request.Stream {
		message["content"] = []any{block}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, jsonObject(message))
		return
	}
	streamClaudeMessage(w, message, block, stop)
}

func streamClaudeMessage(w http.ResponseWriter, message, block map[string]any, stop string) {
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(kind string, fields map[string]any) {
		fields["type"] = kind
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, jsonObject(fields))
	}
	message["content"], message["stop_reason"] = []any{}, nil
	delta := map[string]any{"type": "text_delta", "text": block["text"]}
	start := map[string]any{"type": "text", "text": ""}
	if block["type"] == "tool_use" {
		delta = map[string]any{"type": "input_json_delta", "partial_json": jsonObject(block["input"])}
		start = map[string]any{"type": "tool_use", "id": block["id"], "name": block["name"], "input": map[string]any{}}
	}
	emit("message_start", map[string]any{"message": message})
	emit("content_block_start", map[string]any{"index": 0, "content_block": start})
	emit("content_block_delta", map[string]any{"index": 0, "delta": delta})
	emit("content_block_stop", map[string]any{"index": 0})
	emit("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 1}})
	emit("message_stop", map[string]any{})
}

func locateClient(c ProviderConfig) (path, digest string, err error) {
	if c.Provider != "acp" {
		path, err = resolveClient(clientBinary(c))
		return path, "", err
	}
	program, err := resolveAgent(c)
	if err != nil {
		return "", "", err
	}
	digest, err = program.Fingerprint()
	return program.Program, digest, err
}

func fingerprintClient(c ProviderConfig) (clientFingerprint, error) {
	path, digest, err := locateClient(c)
	if err != nil {
		return clientFingerprint{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return clientFingerprint{}, errors.New("the installed client is no longer available")
	}
	return clientFingerprint{path: path, size: info.Size(), modified: info.ModTime(), identity: info, digest: digest}, nil
}

func checkKey(c ProviderConfig) string {
	return sessionsandbox.Scope(c.Provider, clientBinary(c), jsonObject(c.ACPAgent), c.SessionIsolation.Root, c.SessionIsolation.TempRoot,
		strings.Join(c.SessionIsolation.ReadPaths, "\n"), strings.Join(c.SessionIsolation.AllowedDomains, "\n"), environmentValue(hostEnvironment(c), "HOME"))
}

func checkClientSandbox(ctx context.Context, c ProviderConfig) ([]string, error) {
	for {
		client, missing := fingerprintClient(c)
		limitations, err := checkedClients.run(ctx, checkKey(c), client, func(ctx context.Context) ([]string, error) {
			return tryInstalledClient(ctx, c, client, missing)
		})
		if !errors.Is(err, errCheckDoesNotApply) {
			return limitations, err
		}
	}
}

func tryInstalledClient(ctx context.Context, c ProviderConfig, client clientFingerprint, missing error) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, sessionIsolationCheckLimit)
	defer cancel()
	limitations, err := checkNativeToolSandbox(ctx, c)
	if err == nil {
		err = missing
	}
	if err != nil {
		return nil, err
	}
	after, err := fingerprintClient(c)
	if err != nil {
		return nil, err
	}
	if !client.same(after) {
		return nil, errors.New("the installed client changed while its tool sandbox was being checked; try again")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("the tool sandbox check of %s was not finished: %w", clientName(c), err)
	}
	return limitations, nil
}

func recheckChangedClient(ctx context.Context, c ProviderConfig) (waited time.Duration, err error) {
	if !c.SessionIsolation.Enabled() {
		return 0, nil
	}
	checked, known := checkedClients.print(checkKey(c))
	if !known {
		return 0, nil
	}
	if current, err := fingerprintClient(c); err == nil && checked.same(current) {
		return 0, nil
	}
	started := time.Now()
	if c.Timeout > 0 {
		limited, cancel := context.WithTimeout(ctx, c.Timeout)
		defer cancel()
		ctx = limited
	}
	_, err = checkClientSandbox(ctx, c)
	return time.Since(started), err
}

func unverifiedIsolation(ctx context.Context, err error) (openlinker.RuntimeResult, error) {
	if ctx.Err() != nil {
		return openlinker.RuntimeResult{}, ctx.Err()
	}
	message := "The Agent's local client was updated and its tool sandbox could not be verified again, so the task was not started."
	var violation *sandboxprobe.ViolationError
	if errors.As(err, &violation) {
		message += " " + violation.Error() + "."
	}
	return failedResult("SESSION_ISOLATION_UNVERIFIED", message), nil
}
