package adapters

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpturn"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentdelegation"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agenthost"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentsandbox"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/modelgateway"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerprocess"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

const (
	refuseModelRequests = -1
	defaultSearchPath   = "/usr/bin:/bin:/usr/sbin:/sbin"
	permissionAllow     = "allow"
	permissionReject    = "reject"
	hiddenFromAgent     = "the startup check hides your home directory and the variables of ENV_ALLOWLIST from the agent, so that it cannot use your account"
)

var agentStartLimit = 2 * time.Minute

func validateAgentSettings(c ProviderConfig) error {
	if err := ValidateAgentSettings(c); err != nil {
		return err
	}
	if c.SessionIsolation.Enabled() && c.ACPAPIKey == "" {
		return fmt.Errorf("an isolated agent needs a model key, because logins of this computer stay outside its sandbox; set ACP_API_KEY_FILE or %s", c.ACPAgent.ModelAccess.APIKeyEnv)
	}
	return nil
}

func ValidateAgentSettings(c ProviderConfig) error {
	if c.ACPAgent == nil {
		return errors.New("the acp provider needs an agent definition; set ACP_AGENT or ACP_AGENT_FILE")
	}
	if err := c.ACPAgent.Validate(); err != nil {
		return err
	}
	if _, err := c.ACPAgent.ModelArguments(c.Model); err != nil {
		return err
	}
	access := c.ACPAgent.ModelAccess
	switch {
	case len(c.AllowedTools) != 0:
		return errors.New("ALLOWED_TOOLS cannot be applied to an ACP agent; choose its tools in the agent itself")
	case c.WebSearch:
		return errors.New("WEB_SEARCH cannot be applied to an ACP agent; the agent itself decides about web search")
	case access == nil && (c.ACPAPIKey != "" || c.ACPBaseURL != ""):
		return fmt.Errorf("a model key or address was configured, but the definition of %s has no model_access that says how to pass it on", c.ACPAgent.Name)
	case c.ACPMaxModelRequests < 0:
		return errors.New("ACP_MAX_MODEL_REQUESTS must not be negative")
	}
	if c.ACPAPIKey != "" {
		if err := modelgateway.CheckKey(c.ACPAPIKey); err != nil {
			return err
		}
	}
	if c.ACPBaseURL != "" {
		if _, err := acpagent.ParseUpstream(c.ACPBaseURL); err != nil {
			return fmt.Errorf("ACP_BASE_URL %w", err)
		}
	}
	if c.SessionIsolation.Enabled() {
		return validateIsolatedAgent(c)
	}
	if c.ACPMaxModelRequests != 0 {
		return errors.New("ACP_MAX_MODEL_REQUESTS requires SESSION_ISOLATION=native, because only isolated model requests pass through Agent Node")
	}
	if !slices.Contains([]string{"", permissionReject, permissionAllow}, c.Permission) {
		return errors.New("ACP_PERMISSION must be reject or allow")
	}
	if len(c.DelegationTargets) != 0 && refusesEveryTool(c) {
		return errors.New("DELEGATION_TARGETS without isolation requires ACP_PERMISSION=allow, because the agent may otherwise not use any tool")
	}
	return nil
}

func refusesEveryTool(c ProviderConfig) bool {
	return c.Provider == "acp" && !c.SessionIsolation.Enabled() && c.Permission != permissionAllow
}

func validateIsolatedAgent(c ProviderConfig) error {
	switch {
	case c.Permission != "":
		return errors.New("ACP_PERMISSION requires SESSION_ISOLATION=off; an isolated agent may use its tools because the sandbox limits them")
	case c.HostAuthConcurrency != "":
		return errors.New("HOST_AUTH_CONCURRENCY does not apply to an ACP agent, which never uses a login of this computer in isolation")
	case len(c.SessionIsolation.AllowedDomains) != 0:
		return errors.New("SESSION_NETWORK_DOMAINS cannot be applied to an ACP agent; its sandbox reaches only the model service")
	case c.ACPAgent.ModelAccess == nil:
		return fmt.Errorf("the definition of %s has no model_access, so it can only run with SESSION_ISOLATION=off", c.ACPAgent.Name)
	}
	return nil
}

func hostEnvironment(c ProviderConfig) []string {
	if c.Env == nil {
		return os.Environ()
	}
	return c.Env
}

func openAgentSession(ctx context.Context, c ProviderConfig, r RunContext) (ProviderConfig, func() error, error) {
	scope := sessionsandbox.Scope(c.Provider, c.ACPAgent.ID, r.AgentID, r.Authority.PrincipalScopeID, r.Conversation.SessionKey)
	session, err := sessionsandbox.OpenClient(ctx, c.SessionIsolation, scope)
	if err != nil {
		return c, func() error { return nil }, err
	}
	c.sandbox, c.Workspace, c.SessionStore = session, session.Workspace(), session.Store()
	return c, session.Close, nil
}

type preparedAgent struct {
	config      ProviderConfig
	program     string
	workspace   string
	environment []string
	sandbox     agentsandbox.Sandbox
	gateway     *modelgateway.Gateway
}

func prepareAgent(c ProviderConfig, workspace, key string, maxRequests int64) (*preparedAgent, error) {
	agent := &preparedAgent{config: c, workspace: workspace}
	if c.sandbox == nil {
		path, err := exec.LookPath(clientBinary(c))
		if err != nil {
			return nil, withInstallHint(c, fmt.Errorf("%s is not installed or not in PATH", clientBinary(c)))
		}
		agent.program, agent.environment = path, unisolatedAgentEnvironment(c)
		if maxRequests == refuseModelRequests && hasModelKey(c) {
			return agent, agent.withholdModel(key)
		}
		return agent, nil
	}
	programs, readPaths, err := isolatedPrograms(c)
	if err != nil {
		return nil, err
	}
	access := *c.ACPAgent.ModelAccess
	if c.ACPBaseURL != "" {
		access.Upstream = c.ACPBaseURL
	}
	socket, port := agentsandbox.ModelEndpoint(c.sandbox.Temp())
	agent.gateway, err = modelgateway.Open(modelgateway.Config{
		Access: access, Key: key, MaxRequests: maxRequests, Environment: hostEnvironment(c), Socket: socket, Port: port,
	})
	if err != nil {
		return nil, err
	}
	variables := map[string]string{access.APIKeyEnv: agent.gateway.Token(), access.BaseURLEnv: agent.gateway.URL()}
	maps.Copy(variables, c.ACPAgent.Env)
	maps.Copy(variables, c.ACPAgent.IsolatedEnv)
	agent.program = programs[0].Path
	agent.sandbox = agentsandbox.Sandbox{
		Programs: programs, ReadPaths: readPaths, Workspace: workspace, Home: c.sandbox.ToolHome(), Temp: c.sandbox.Temp(), PolicyPath: c.sandbox.PolicyPath(),
		Model:        agentsandbox.Model{Port: agent.gateway.Port(), Socket: socket},
		MaxFileBytes: c.SessionIsolation.Limits.MaxFileBytes, MaxProcesses: c.SessionIsolation.Limits.MaxProcesses, Environment: variables,
	}
	if c.DelegationSocket != "" {
		agent.sandbox.Sockets = []string{c.DelegationSocket}
	}
	return agent, nil
}

func hasModelKey(c ProviderConfig) bool {
	access := c.ACPAgent.ModelAccess
	return access != nil && (c.ACPAPIKey != "" || environmentValue(hostEnvironment(c), access.APIKeyEnv) != "")
}

func UsesUncheckedLogin(c ProviderConfig) bool {
	return c.Provider == "acp" && !c.SessionIsolation.Enabled() && !hasModelKey(c)
}

func (agent *preparedAgent) withholdModel(key string) (err error) {
	access := *agent.config.ACPAgent.ModelAccess
	agent.gateway, err = modelgateway.Open(modelgateway.Config{Access: access, Key: key, MaxRequests: refuseModelRequests, Environment: hostEnvironment(agent.config)})
	if err != nil {
		return err
	}
	agent.environment = replaceEnvironment(agent.environment, map[string]string{
		access.APIKeyEnv: agent.gateway.Token(), access.BaseURLEnv: agent.gateway.URL(),
		"NO_PROXY": strings.TrimPrefix(environmentValue(agent.environment, "NO_PROXY")+",127.0.0.1", ","),
	})
	return nil
}

func withInstallHint(c ProviderConfig, err error) error {
	if c.ACPAgent.InstallHint == "" {
		return err
	}
	return fmt.Errorf("%w; install it with: %s", err, c.ACPAgent.InstallHint)
}

func resolveAgent(c ProviderConfig) (*agentsandbox.Runtime, error) {
	search := environmentValue(hostEnvironment(c), "PATH")
	if search == "" {
		search = defaultSearchPath
	}
	program, err := agentsandbox.Resolve(clientBinary(c), search)
	if err != nil {
		return nil, withInstallHint(c, err)
	}
	return program, nil
}

func isolatedPrograms(c ProviderConfig) ([]*agentsandbox.Runtime, []string, error) {
	environment := hostEnvironment(c)
	home := environmentValue(environment, "HOME")
	if !filepath.IsAbs(home) {
		return nil, nil, errors.New("native isolation requires the absolute HOME of the Node user")
	}
	protected := protectedPaths(c, environment)
	readPaths, err := grantedReadPaths(c.SessionIsolation, protected)
	if err != nil {
		return nil, nil, err
	}
	if err := checkReadableDirectories(c.SessionIsolation, protected, agentsandbox.SystemDirectories()); err != nil {
		return nil, nil, err
	}
	program, err := resolveAgent(c)
	if err != nil {
		return nil, nil, err
	}
	programs := []*agentsandbox.Runtime{program}
	if c.DelegationSocket != "" {
		proxy, err := delegationProgram(c)
		if err != nil {
			return nil, nil, err
		}
		runtime, err := agentsandbox.Resolve(proxy, "")
		if err != nil {
			return nil, nil, fmt.Errorf("the tool connection of Agent Node cannot be prepared: %w", err)
		}
		programs = append(programs, runtime)
	}
	private := make([]string, 0, len(protected))
	for _, path := range protected {
		if path != "" {
			private = append(private, canonicalProspectivePath(path))
		}
	}
	for _, runtime := range programs {
		if err := runtime.CheckPrivate(canonicalProspectivePath(home), private); err != nil {
			return nil, nil, err
		}
		if holdDataDirectory(c.SessionIsolation, runtime.Trees) {
			return nil, nil, errors.New("the agent program is installed so that it would expose the data directory of the Node; install it in its own directory")
		}
	}
	return programs, readPaths, nil
}

func delegationProgram(c ProviderConfig) (string, error) {
	path, err := filepath.Abs(c.DelegationProxyBin)
	if err != nil {
		return "", errors.New("the tool connection of Agent Node cannot be located")
	}
	return path, nil
}

func unisolatedAgentEnvironment(c ProviderConfig) []string {
	allowed := append([]string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE"}, c.EnvAllowlist...)
	values := maps.Clone(c.ACPAgent.Env)
	if values == nil {
		values = map[string]string{}
	}
	if access := c.ACPAgent.ModelAccess; access != nil {
		allowed = append(allowed, access.APIKeyEnv, access.BaseURLEnv)
		if c.ACPAPIKey != "" {
			values[access.APIKeyEnv] = c.ACPAPIKey
		}
		address := cmp.Or(c.ACPBaseURL, environmentValue(hostEnvironment(c), access.BaseURLEnv))
		if address == "" && hasModelKey(c) {
			address = access.Upstream
		}
		if address != "" {
			values[access.BaseURLEnv] = address
		}
	}
	return replaceEnvironment(sanitizedEnvironment(removeDelegationSocket(hostEnvironment(c)), allowed), values)
}

func withEmptyHome(environment []string, home string) []string {
	values, kept := map[string]string{"HOME": home}, make([]string, 0, len(environment))
	for _, entry := range environment {
		switch name, _, _ := strings.Cut(entry, "="); name {
		case "HOMEDRIVE", "HOMEPATH":
			continue
		case "USERPROFILE", "APPDATA", "LOCALAPPDATA":
			values[name] = home
		}
		kept = append(kept, entry)
	}
	return replaceEnvironment(kept, values)
}

func (agent *preparedAgent) close() {
	if agent.gateway != nil {
		agent.gateway.Close()
	}
}

func (agent *preparedAgent) command(ctx context.Context, program string, arguments ...string) (*exec.Cmd, func() error, error) {
	if agent.config.sandbox != nil {
		return agent.sandbox.Command(ctx, program, arguments...)
	}
	command := exec.CommandContext(ctx, program, arguments...)
	command.Dir, command.Env = agent.workspace, agent.environment
	providerprocess.ConfigureTree(command)
	return command, func() error { return nil }, nil
}

func (agent *preparedAgent) start(ctx context.Context) (acpturn.Process, error) {
	model, err := agent.config.ACPAgent.ModelArguments(agent.config.Model)
	if err != nil {
		return acpturn.Process{}, err
	}
	command, release, err := agent.command(ctx, agent.program, append(slices.Clone(agent.config.ACPAgent.Args), model...)...)
	return acpturn.Process{Command: command, Cleanup: release, TrackDescendants: agent.config.sandbox == nil, Started: sessionStarted(agent.config)}, cmp.Or(confirmSession(agent.config), err)
}

func (agent *preparedAgent) turn() (acpturn.Config, error) {
	config := acpturn.Config{
		Prepare: agent.start, Workspace: agent.workspace, AuthMethodID: agent.config.ACPAgent.AuthMethodID, ClientVersion: agent.config.Version,
		ModelAccess: agent.config.ACPAgent.ModelAccess, Clean: agent.clean, AllowTools: !refusesEveryTool(agent.config), StartTimeout: agentStartLimit,
	}
	if agent.config.DelegationSocket == "" {
		return config, nil
	}
	proxy, err := delegationProgram(agent.config)
	config.MCPServers = []acpturn.MCPServer{{
		Name: "openlinker_delegation", Command: proxy, Args: agenthost.DelegationProxyArguments("acp"),
		Env: map[string]string{agentdelegation.SocketEnvironment: agent.config.DelegationSocket},
	}}
	return config, err
}

func (agent *preparedAgent) run(ctx context.Context, program string, arguments ...string) (output string, runErr, cleanupErr error) {
	command, release, err := agent.command(ctx, program, arguments...)
	if err != nil {
		return "", err, confirmSession(agent.config)
	}
	tail := &outputTail{}
	command.Stdout, command.Stderr = tail, tail
	runErr, cleanupErr = runClient(command, agent.config)
	return tail.WholeLines(), runErr, errors.Join(cleanupErr, release())
}

func (agent *preparedAgent) version(ctx context.Context) (string, error) {
	definition := agent.config.ACPAgent
	if definition.MinimumVersion == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, agentStartLimit)
	defer cancel()
	output, err, cleanupErr := agent.run(ctx, agent.program, definition.VersionArgs...)
	if cleanupErr != nil {
		return "", cleanupErr
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("%s did not report its version in time", definition.Name)
	}
	if err != nil {
		return "", agent.cannot("report its version", boundedText(agent.clean(strings.TrimSpace(output)), 500, err.Error()))
	}
	return definition.CheckVersion(output)
}

func (agent *preparedAgent) cannot(goal, detail string) error {
	message := fmt.Sprintf("%s could not %s: %s", agent.config.ACPAgent.Name, goal, detail)
	if agent.config.sandbox == nil {
		message += " (" + hiddenFromAgent + ")"
	}
	return errors.New(message)
}

func (agent *preparedAgent) granted() []string {
	paths := slices.Clone(agent.sandbox.ReadPaths)
	for _, program := range agent.sandbox.Programs {
		paths = slices.Concat(paths, program.Files, program.Trees, program.Search, slices.Collect(maps.Keys(program.Links)))
	}
	return paths
}

func (agent *preparedAgent) opensSession(ctx context.Context) error {
	return agent.starts(ctx, acpturn.Check, "open and close a session")
}

func (agent *preparedAgent) introducesItself(ctx context.Context) error {
	return agent.starts(ctx, acpturn.Introduce, "introduce itself")
}

func (agent *preparedAgent) starts(ctx context.Context, check func(context.Context, acpturn.Config) error, goal string) error {
	turn, err := agent.turn()
	if err != nil {
		return err
	}
	err = check(ctx, turn)
	if err == nil || IsCleanupFailure(err) {
		return err
	}
	name := agent.config.ACPAgent.Name
	if agent.gateway != nil {
		outcome := agent.gateway.Outcome()
		if outcome.LimitReached {
			return fmt.Errorf("%s could not %s without asking its model service. The startup check never uses the model account, so an agent must be able to do that by itself", name, goal)
		}
		if outcome.Blocked != "" {
			return fmt.Errorf("%s asked its model service for %s while starting, which its agent definition does not allow: %s", name, outcome.Blocked, agent.clean(err.Error()))
		}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s did not %s in time", name, goal)
	}
	return agent.cannot(goal, agent.clean(err.Error()))
}

func checkAgentProgram(ctx context.Context, c ProviderConfig) (version string, resultErr error) {
	if err := validateAgentSettings(c); err != nil {
		return "", err
	}
	nonce, err := randomHex()
	if err != nil {
		return "", err
	}
	if !c.SessionIsolation.Enabled() {
		return checkUnisolatedAgent(ctx, c, nonce)
	}
	session, err := sessionsandbox.OpenClient(ctx, c.SessionIsolation, sessionsandbox.Scope("version-check", c.Provider, nonce))
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, session.Discard()) }()
	c.sandbox = session
	agent, err := prepareAgent(c, session.Workspace(), nonce, refuseModelRequests)
	if err != nil {
		return "", err
	}
	defer agent.close()
	return agent.version(ctx)
}

func checkUnisolatedAgent(ctx context.Context, c ProviderConfig, nonce string) (string, error) {
	directory, err := os.MkdirTemp("", "openlinker-agent-check-")
	if err != nil {
		return "", errors.New("cannot create a temporary directory for the agent check")
	}
	defer func() { _ = os.RemoveAll(directory) }()
	workspace, home := filepath.Join(directory, "workspace"), filepath.Join(directory, "home")
	if errors.Join(os.Mkdir(workspace, 0o700), os.Mkdir(home, 0o700)) != nil {
		return "", errors.New("cannot create a temporary directory for the agent check")
	}
	c.EnvAllowlist = nil
	agent, err := prepareAgent(c, workspace, nonce, refuseModelRequests)
	if err != nil {
		return "", err
	}
	defer agent.close()
	agent.environment = withEmptyHome(agent.environment, home)
	version, err := agent.version(ctx)
	if err != nil {
		return "", err
	}
	if UsesUncheckedLogin(c) {
		return version, agent.introducesItself(ctx)
	}
	return version, agent.opensSession(ctx)
}
