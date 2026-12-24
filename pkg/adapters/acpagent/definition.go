package acpagent

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providerpreflight"
)

const (
	maxDefinitionBytes = 64 << 10
	maxListEntries     = 64
	maxTextBytes       = 4096
	modelSlot          = "{model}"
	minErrorText       = 6
)

//go:embed agents/*.json
var builtins embed.FS

var (
	agentIDPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	envNamePattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	modelPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,199}$`)
	versionPattern  = regexp.MustCompile(`\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.+-]+)?`)
	minimumPattern  = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	headerPattern   = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	schemePattern   = regexp.MustCompile(`^[A-Za-z0-9-]{0,32}$`)
	routePattern    = regexp.MustCompile(`^(/[A-Za-z0-9._:~*-]+)+$`)
	upstreamPattern = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)*/?$`)

	reservedEnvironment = []string{
		"HOME", "PATH", "USER", "LOGNAME", "SHELL", "PWD", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL",
		"ENV", "BASH_ENV", "IFS", "NODE_OPTIONS", "NODE_PATH", "NODE_EXTRA_CA_CERTS", "NODE_TLS_REJECT_UNAUTHORIZED",
		"OPENSSL_CONF", "SSL_CERT_FILE", "SSL_CERT_DIR", "PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME",
		"PERL5OPT", "PERL5LIB", "RUBYOPT", "RUBYLIB", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	}
	reservedPrefixes = []string{"LD_", "DYLD_", "OPENLINKER_", "XDG_"}
	framingHeaders   = []string{"Host", "Connection", "Content-Length", "Content-Type", "Transfer-Encoding", "Upgrade", "Trailer", "Te", "Cookie", "Proxy-Authorization", "Expect"}
)

type Definition struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Command        string            `json:"command"`
	Args           []string          `json:"args,omitempty"`
	ModelArgs      []string          `json:"model_args,omitempty"`
	VersionArgs    []string          `json:"version_args,omitempty"`
	MinimumVersion string            `json:"minimum_version,omitempty"`
	InstallHint    string            `json:"install_hint,omitempty"`
	AuthMethodID   string            `json:"auth_method_id,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	IsolatedEnv    map[string]string `json:"isolated_env,omitempty"`
	ModelAccess    *ModelAccess      `json:"model_access,omitempty"`
}

type ModelAccess struct {
	APIKeyEnv   string   `json:"api_key_env"`
	BaseURLEnv  string   `json:"base_url_env"`
	Upstream    string   `json:"upstream"`
	AuthHeader  string   `json:"auth_header"`
	AuthScheme  string   `json:"auth_scheme,omitempty"`
	AuthErrors  []string `json:"auth_errors,omitempty"`
	UsageErrors []string `json:"usage_errors,omitempty"`
	Routes      []Route  `json:"routes"`
}

type Meaning string

const (
	Unexplained  Meaning = ""
	KeyRefused   Meaning = "key_refused"
	UsageLimited Meaning = "usage_limited"
	Unavailable  Meaning = "unavailable"
)

func (access *ModelAccess) Meaning(status int64, text string) Meaning {
	var refused, limited []string
	if access != nil {
		refused, limited = access.AuthErrors, access.UsageErrors
	}
	mentioned := func(marker string) bool { return strings.Contains(text, marker) }
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden, slices.ContainsFunc(refused, mentioned):
		return KeyRefused
	case status == http.StatusTooManyRequests, status == http.StatusPaymentRequired, slices.ContainsFunc(limited, mentioned):
		return UsageLimited
	case status >= http.StatusInternalServerError && status < 600:
		return Unavailable
	}
	return Unexplained
}

type Route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

func Names() []string {
	entries, err := builtins.ReadDir("agents")
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, strings.TrimSuffix(entry.Name(), ".json"))
	}
	return names
}

func Builtin(id string) (Definition, error) {
	if !slices.Contains(Names(), id) {
		return Definition{}, fmt.Errorf("unknown built-in agent; choose one of %s or describe the agent in a definition file", strings.Join(Names(), ", "))
	}
	raw, err := builtins.ReadFile("agents/" + id + ".json")
	if err != nil {
		return Definition{}, err
	}
	return Parse(raw)
}

func Load(path string) (Definition, error) {
	if !filepath.IsAbs(path) {
		return Definition{}, errors.New("the agent definition file needs an absolute path")
	}
	file, err := os.Open(path)
	if err != nil {
		return Definition{}, errors.New("the agent definition file cannot be opened")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return Definition{}, errors.New("the agent definition must be a regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o022 != 0 {
		return Definition{}, errors.New("the agent definition file must not be writable by other users")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxDefinitionBytes+1))
	if err != nil {
		return Definition{}, errors.New("the agent definition file cannot be read")
	}
	if len(raw) > maxDefinitionBytes {
		return Definition{}, errors.New("the agent definition file is too large")
	}
	return Parse(raw)
}

func Parse(raw []byte) (Definition, error) {
	var definition Definition
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&definition); err != nil {
		return Definition{}, fmt.Errorf("the agent definition is not valid JSON for this format: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Definition{}, errors.New("the agent definition must contain exactly one JSON object")
	}
	if err := definition.Validate(); err != nil {
		return Definition{}, err
	}
	return definition, nil
}

func invalid(field, reason string) error {
	return fmt.Errorf("agent definition field %s %s", field, reason)
}

func (definition Definition) Validate() error {
	if !agentIDPattern.MatchString(definition.ID) {
		return invalid("id", "must use lowercase letters, digits and hyphens")
	}
	if !singleLine(definition.Name, 80) || strings.TrimSpace(definition.Name) == "" {
		return invalid("name", "must be a short single line")
	}
	if !validCommand(definition.Command) {
		return invalid("command", "must be a program name or an absolute path, without arguments")
	}
	for _, list := range []struct {
		field  string
		values []string
	}{{"args", definition.Args}, {"model_args", definition.ModelArgs}, {"version_args", definition.VersionArgs}} {
		if err := validateArguments(list.field, list.values); err != nil {
			return err
		}
	}
	if len(definition.ModelArgs) > 0 && strings.Count(strings.Join(definition.ModelArgs, "\n"), modelSlot) != 1 {
		return invalid("model_args", "must contain "+modelSlot+" exactly once")
	}
	if definition.MinimumVersion != "" && !minimumPattern.MatchString(definition.MinimumVersion) {
		return invalid("minimum_version", "must look like 1.2.3")
	}
	if definition.MinimumVersion != "" && len(definition.VersionArgs) == 0 {
		return invalid("version_args", "is required with minimum_version")
	}
	if !singleLine(definition.InstallHint, 200) {
		return invalid("install_hint", "must be a short single line")
	}
	if !singleLine(definition.AuthMethodID, 128) {
		return invalid("auth_method_id", "must be a short single line")
	}
	if definition.ModelAccess != nil {
		if err := definition.ModelAccess.validate(); err != nil {
			return err
		}
	}
	for name := range definition.IsolatedEnv {
		if _, twice := definition.Env[name]; twice {
			return invalid("isolated_env."+name, "is already set in env")
		}
	}
	if err := definition.validateEnvironment("env", definition.Env); err != nil {
		return err
	}
	return definition.validateEnvironment("isolated_env", definition.IsolatedEnv)
}

func (definition Definition) validateEnvironment(field string, variables map[string]string) error {
	if len(variables) > maxListEntries {
		return invalid(field, "has too many entries")
	}
	for name, value := range variables {
		if !envNamePattern.MatchString(name) {
			return invalid(field, "contains an invalid variable name")
		}
		if reserved(name) {
			return invalid(field+"."+name, "is controlled by Agent Node")
		}
		if access := definition.ModelAccess; access != nil && (name == access.APIKeyEnv || name == access.BaseURLEnv) {
			return invalid(field+"."+name, "is supplied through model_access")
		}
		if !singleLine(value, maxTextBytes) {
			return invalid(field+"."+name, "must be a single line")
		}
	}
	return nil
}

func (access ModelAccess) validate() error {
	for _, variable := range []struct{ field, name string }{{"api_key_env", access.APIKeyEnv}, {"base_url_env", access.BaseURLEnv}} {
		if !envNamePattern.MatchString(variable.name) || reserved(variable.name) {
			return invalid("model_access."+variable.field, "must name a variable the agent reads for this purpose")
		}
	}
	if access.APIKeyEnv == access.BaseURLEnv {
		return invalid("model_access.base_url_env", "must differ from api_key_env")
	}
	if _, err := ParseUpstream(access.Upstream); err != nil {
		return invalid("model_access.upstream", err.Error())
	}
	if !headerPattern.MatchString(access.AuthHeader) || slices.ContainsFunc(framingHeaders, func(name string) bool { return strings.EqualFold(name, access.AuthHeader) }) {
		return invalid("model_access.auth_header", "must name the header that carries the model key")
	}
	if !schemePattern.MatchString(access.AuthScheme) {
		return invalid("model_access.auth_scheme", "must be a single word such as Bearer")
	}
	for _, list := range []struct {
		field string
		texts []string
	}{{"auth_errors", access.AuthErrors}, {"usage_errors", access.UsageErrors}} {
		if len(list.texts) > maxListEntries || slices.ContainsFunc(list.texts, func(text string) bool { return len(strings.TrimSpace(text)) < minErrorText || !singleLine(text, 200) }) {
			return invalid("model_access."+list.field, "must list short, distinctive texts from the service's error messages")
		}
	}
	if len(access.Routes) == 0 || len(access.Routes) > maxListEntries {
		return invalid("model_access.routes", "must list the model requests the agent makes")
	}
	for index, route := range access.Routes {
		field := fmt.Sprintf("model_access.routes[%d]", index)
		if route.Method != "GET" && route.Method != "POST" {
			return invalid(field, "must use GET or POST")
		}
		if !validRoutePath(route.Path) {
			return invalid(field, "must be a plain path, with * only as part of a longer path")
		}
	}
	return nil
}

func ParseUpstream(raw string) (*url.URL, error) {
	address, err := url.Parse(raw)
	if err != nil || address.Host == "" || address.Hostname() == "" || address.Opaque != "" || address.User != nil || address.RawQuery != "" ||
		address.ForceQuery || address.Fragment != "" || address.RawPath != "" || !upstreamPattern.MatchString(address.Path) || dotSegments(address.Path) {
		return nil, errors.New("must be a plain address without credentials, query or fragment")
	}
	if address.Scheme != "https" && (address.Scheme != "http" || !loopbackHost(address.Hostname())) {
		return nil, errors.New("must use https, or http only for a service on this computer")
	}
	address.Path = strings.TrimSuffix(address.Path, "/")
	return address, nil
}

func loopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func dotSegments(path string) bool {
	return slices.ContainsFunc(strings.Split(path, "/"), func(segment string) bool { return segment == "." || segment == ".." })
}

func validRoutePath(path string) bool {
	return len(path) <= maxTextBytes && routePattern.MatchString(path) && !dotSegments(path) && strings.Trim(path, "/*") != ""
}

func validCommand(command string) bool {
	if command == "" || !singleLine(command, maxTextBytes) {
		return false
	}
	if filepath.IsAbs(command) {
		return filepath.Clean(command) == command
	}
	return !strings.ContainsAny(command, "/\\ \t")
}

func validateArguments(field string, values []string) error {
	if len(values) > maxListEntries {
		return invalid(field, "has too many entries")
	}
	for _, value := range values {
		if value == "" || !singleLine(value, maxTextBytes) {
			return invalid(field, "contains an empty or multi-line argument")
		}
	}
	return nil
}

func singleLine(value string, maximum int) bool {
	return len(value) <= maximum && !strings.ContainsFunc(value, func(char rune) bool { return char < ' ' || char == 0x7f })
}

func reserved(name string) bool {
	upper := strings.ToUpper(name)
	return slices.Contains(reservedEnvironment, upper) || slices.ContainsFunc(reservedPrefixes, func(prefix string) bool { return strings.HasPrefix(upper, prefix) })
}

func (definition Definition) ModelArguments(model string) ([]string, error) {
	if model == "" {
		return nil, nil
	}
	if len(definition.ModelArgs) == 0 {
		return nil, fmt.Errorf("the definition of %s has no model_args, so a model cannot be selected", definition.Name)
	}
	if !modelPattern.MatchString(model) {
		return nil, errors.New("the model name contains unsupported characters")
	}
	arguments := make([]string, len(definition.ModelArgs))
	for index, argument := range definition.ModelArgs {
		arguments[index] = strings.Replace(argument, modelSlot, model, 1)
	}
	return arguments, nil
}

func (definition Definition) CheckVersion(output string) (string, error) {
	if definition.MinimumVersion == "" {
		return "", nil
	}
	version := versionPattern.FindString(output)
	if version == "" || !providerpreflight.AtLeast(version, definition.MinimumVersion) {
		message := fmt.Sprintf("%s %s or newer is required", definition.Name, definition.MinimumVersion)
		if version != "" {
			message += "; the installed version is " + version
		}
		if definition.InstallHint != "" {
			message += "; install it with: " + definition.InstallHint
		}
		return "", errors.New(message)
	}
	return version, nil
}
