package adapters

import (
	"cmp"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/provideroutput"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

const (
	keyLabel          = "[key]"
	modelServiceLabel = "[model service]"
	workspaceLabel    = "[workspace]"
	sessionsLabel     = "[sessions]"
	temporaryLabel    = "[temporary files]"
	homeLabel         = "~"
	shortestKey       = 8
)

var (
	keyVariable  = regexp.MustCompile(`(?i)key|token|secret|password|credential`)
	addressLogin = regexp.MustCompile(`://([^\s/?#]+)@`)
	nameStarted  = regexp.MustCompile(`(?:^|[^\\])\w[.-]?$`)
	nameGoesOn   = regexp.MustCompile(`^[.-]?\w`)
	usualPorts   = map[string]string{"http": "80", "https": "443", "ws": "80", "wss": "443"}
)

type privateText struct {
	values    [][2]string
	addresses []modelAddress
	longest   int
}

type modelAddress struct {
	mention     *regexp.Regexp
	port        string
	local, word bool
}

type hiddenText struct {
	start, end int
	label      string
}

func (config ProviderConfig) privateText() *privateText {
	private := &privateText{}
	for _, label := range []string{keyLabel, modelServiceLabel, workspaceLabel, sessionsLabel, temporaryLabel} {
		private.hide(label, label)
	}
	private.hideSettings(config)
	if config.seller != nil {
		private.hideSettings(*config.seller)
	}
	return private
}

func (private *privateText) hideSettings(config ProviderConfig) {
	environment := hostEnvironment(config)
	private.hide(keyLabel, config.ACPAPIKey, config.codexGatewayKey)
	private.hideAddresses(config.CodexBaseURL, config.ClaudeBaseURL, config.ACPBaseURL, environmentValue(environment, "ANTHROPIC_BASE_URL"))
	variables := environment
	if agent := config.ACPAgent; agent != nil {
		variables = slices.Concat(environment, environmentMap(agent.Env), environmentMap(agent.IsolatedEnv))
		if access := agent.ModelAccess; access != nil {
			private.hide(keyLabel, strings.TrimSpace(environmentValue(environment, access.APIKeyEnv)))
			private.hideAddresses(access.Upstream, environmentValue(environment, access.BaseURLEnv))
		}
	}
	for _, entry := range variables {
		name, value, _ := strings.Cut(entry, "=")
		if value = strings.TrimSpace(value); len(value) >= shortestKey && keyVariable.MatchString(name) {
			private.hide(keyLabel, value)
		}
	}
	workspace := strings.TrimSpace(config.Workspace)
	if workspace == "" && !config.SessionIsolation.Enabled() {
		workspace = "."
	}
	private.hidePlaces(workspaceLabel, workspace)
	if session := config.sandbox; session != nil {
		private.hidePlaces(homeLabel, session.ToolHome())
		private.hidePlaces(temporaryLabel, session.Temp())
	}
	private.hidePlaces(temporaryLabel, config.SessionIsolation.TempRoot)
	private.hidePlaces(sessionsLabel, config.SessionIsolation.Root)
	private.hidePlaces(homeLabel, environmentValue(environment, "HOME"), environmentValue(environment, "USERPROFILE"))
}

func (private *privateText) hide(label string, values ...string) {
	for _, value := range values {
		if len(value) > 1 {
			private.values = append(private.values, [2]string{value, label})
			private.longest = max(private.longest, len(value))
		}
		for end, char := range value {
			if lines := value[end+1:]; (char == '\r' || char == '\n') && len(lines) >= shortestKey {
				private.values = append(private.values, [2]string{lines, label})
			}
		}
	}
}

func (private *privateText) hidePlaces(label string, places ...string) {
	for _, place := range places {
		if absolute, err := filepath.Abs(place); place != "" && err == nil {
			private.hide(label, absolute, canonicalProspectivePath(absolute))
		}
	}
}

func (private *privateText) hideAddresses(addresses ...string) {
	for _, address := range addresses {
		service, err := url.Parse(strings.TrimSpace(address))
		if err != nil || service.Hostname() == "" {
			continue
		}
		host := strings.ToLower(service.Hostname())
		known := modelAddress{
			port:  cmp.Or(service.Port(), usualPorts[service.Scheme]),
			local: host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host).IsLoopback(),
			word:  !strings.ContainsAny(host, ".:"),
		}
		name := regexp.QuoteMeta(host)
		for _, path := range slices.Compact([]string{service.EscapedPath(), service.Path}) {
			known.mention, err = regexp.Compile(`(?i)(?:([a-z]+)://(?:[^\s/?#]*@)?)?(?:\[` + name + `\]|` + name + `)(?::(\d+))?(` + regexp.QuoteMeta(strings.TrimRight(path, "/")) + `)?`)
			if err == nil {
				private.addresses = append(private.addresses, known)
				private.longest = max(private.longest, len(path))
			}
		}
	}
}

func (address modelAddress) in(text string) []hiddenText {
	var found []hiddenText
	for _, match := range address.mention.FindAllStringSubmatchIndex(text, -1) {
		part := func(group int) string {
			if match[2*group] < 0 {
				return ""
			}
			return text[match[2*group]:match[2*group+1]]
		}
		scheme, port, start, end := strings.ToLower(part(1)), part(2), match[0], match[1]
		path := len(part(3))
		if path > 0 && nameGoesOn.MatchString(text[end:]) {
			end -= path
		}
		before, after := text[:start], text[end:]
		switch {
		case scheme == "" && nameStarted.MatchString(before[max(0, len(before)-3):]):
		case port == "" && nameGoesOn.MatchString(after):
		case address.local && cmp.Or(port, usualPorts[scheme]) != address.port:
		case address.word && path == 0 && strings.HasPrefix(after, "@"):
		case address.word && scheme == "" && (partOfAPath(before, after, port) || insideAnAddress(before)):
		default:
			found = append(found, hiddenText{start, end, modelServiceLabel})
		}
	}
	return found
}

func partOfAPath(before, after, port string) bool {
	return strings.HasSuffix(before, "/") || strings.HasSuffix(before, `\`) || port == "" && (strings.HasPrefix(after, "/") || strings.HasPrefix(after, `\`))
}

func insideAnAddress(before string) bool {
	return strings.Contains(before[strings.LastIndexAny(before, " \t\r\n\"'<>()")+1:], "://")
}

func (private *privateText) in(text string) []hiddenText {
	var found []hiddenText
	for _, value := range private.values {
		for from := 0; ; {
			next := strings.Index(text[from:], value[0])
			if next < 0 {
				break
			}
			found = append(found, hiddenText{from + next, from + next + len(value[0]), value[1]})
			from += next + 1
		}
	}
	for _, address := range private.addresses {
		found = append(found, address.in(text)...)
	}
	for _, login := range addressLogin.FindAllStringSubmatchIndex(text, -1) {
		found = append(found, hiddenText{login[2], login[3], keyLabel})
	}
	slices.SortStableFunc(found, func(one, other hiddenText) int { return one.start - other.start })
	return withoutOverlaps(found)
}

func withoutOverlaps(found []hiddenText) []hiddenText {
	whole, longest := found[:0], 0
	for _, next := range found {
		length := next.end - next.start
		if len(whole) == 0 || next.start >= whole[len(whole)-1].end {
			whole, longest = append(whole, next), length
			continue
		}
		last := &whole[len(whole)-1]
		last.end = max(last.end, next.end)
		if length > longest {
			last.label, longest = next.label, length
		}
	}
	return whole
}

func lastGap(text string) int {
	return max(0, strings.LastIndexAny(text, " \t\r\n"))
}

func (private *privateText) clean(text string) string {
	const limit = provideroutput.MaxDiagnosticBytes
	end := len(text)
	if end > limit {
		text = text[:min(end, limit+private.longest)]
		end = lastGap(text[:limit])
	}
	found := private.in(text)
	for _, hidden := range slices.Backward(found) {
		if hidden.start < end && end < hidden.end {
			end = lastGap(text[:hidden.start])
		}
	}
	var cleaned strings.Builder
	shown := 0
	for _, hidden := range found {
		if hidden.start >= end {
			break
		}
		cleaned.WriteString(text[shown:hidden.start] + hidden.label)
		shown = hidden.end
	}
	return cleaned.String() + text[shown:end]
}

func (config ProviderConfig) withoutPrivateText(text string) string {
	return config.privateText().clean(text)
}

type cleanedError struct {
	text  string
	cause error
}

func (cleaned *cleanedError) Error() string { return cleaned.text }

func (cleaned *cleanedError) Unwrap() error { return cleaned.cause }

func (config ProviderConfig) outcomeWithoutPrivateText(result openlinker.RuntimeResult, err error) (openlinker.RuntimeResult, error) {
	if result.Error != nil {
		failure := *result.Error
		failure.Message = config.withoutPrivateText(failure.Message)
		result.Error = &failure
	}
	if err != nil {
		if text := config.withoutPrivateText(err.Error()); text != err.Error() {
			err = &cleanedError{text, err}
		}
	}
	return result, err
}
