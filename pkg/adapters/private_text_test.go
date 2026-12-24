//go:build darwin || linux

package adapters

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/sandboxprobe"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/provideroutput"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestTheAddressOfTheModelServiceIsHiddenInEveryForm(t *testing.T) {
	for name, test := range map[string]struct{ address, text, want string }{
		"as configured":             {"https://llm.example.internal:8443/tenant", "POST https://llm.example.internal:8443/tenant/v1/chat failed", "POST [model service]/v1/chat failed"},
		"as a client writes it":     {"https://LLM.Example.internal:443/Tenant/", "fetch https://llm.example.internal/Tenant/v1 failed", "fetch [model service]/v1 failed"},
		"only its name":             {"https://llm.example.internal:8443/tenant", "getaddrinfo ENOTFOUND llm.example.internal", "getaddrinfo ENOTFOUND [model service]"},
		"another port of its host":  {"https://llm.example.internal:8443", "connect ECONNREFUSED llm.example.internal:9000, lost llm.example.internal:9000-2", "connect ECONNREFUSED [model service], lost [model service]-2"},
		"with a login":              {"https://seller:secret@llm.example.internal", "https://seller:secret@llm.example.internal/v1 refused", "[model service]/v1 refused"},
		"an IPv6 address":           {"https://[fd00::12]:8443", "connect ECONNREFUSED fd00::12:8443 for https://[fd00::12]:8443/v1", "connect ECONNREFUSED [model service] for [model service]/v1"},
		"on this computer":          {"http://127.0.0.1:11434/v1", "connect ECONNREFUSED 127.0.0.1:11434, tool server 127.0.0.1:3000", "connect ECONNREFUSED [model service], tool server 127.0.0.1:3000"},
		"by a local name":           {"http://localhost:11434", "localhost:11434 is busy, localhost:114340 is not", "[model service] is busy, localhost:114340 is not"},
		"a name inside of words":    {"https://api:8443", "rapid api failed", "rapid [model service] failed"},
		"a path with signs":         {"https://llm.example.internal/te(nant.v1", "https://llm.example.internal/te(nant.v1/chat failed", "[model service]/chat failed"},
		"a path in both forms":      {"https://llm.example.internal/my%20tenant", "https://llm.example.internal/my%20tenant/v1 or https://llm.example.internal/my tenant/v1", "[model service]/v1 or [model service]/v1"},
		"a path that is no text":    {"https://llm.example.internal/a%FFb", "https://llm.example.internal/a%FFb/v1 failed", "[model service]/v1 failed"},
		"a similar path":            {"https://llm.example.internal/te", "https://llm.example.internal/tenant/v1 failed", "[model service]/tenant/v1 failed"},
		"another protocol":          {"https://llm.example.internal/tenant", "wss://seller:secret@llm.example.internal/tenant/v1 failed", "[model service]/v1 failed"},
		"the end of a sentence":     {"https://llm.example.internal/tenant", "Lost https://llm.example.internal/tenant. Is llm.example.internal... up?", "Lost [model service]. Is [model service]... up?"},
		"between other letters":     {"https://llm.example.internal", "无法连接llm.example.internal，请重试", "无法连接[model service]，请重试"},
		"after a written escape":    {"https://llm.example.internal", `failed\nllm.example.internal refused`, `failed\n[model service] refused`},
		"similar names":             {"https://llm.example", "llm.example.org, https://docs.llm.example/me, my-llm.example, llm.example-2, llm.examples", "llm.example.org, https://docs.llm.example/me, my-llm.example, llm.example-2, llm.examples"},
		"similar numbers":           {"http://10.0.0.5:8000", "10.0.0.5, 10.0.0.50, 110.0.0.5, 10.0.0.5.6, 10.0.0.5:9000", "[model service], 10.0.0.50, 110.0.0.5, 10.0.0.5.6, [model service]"},
		"a short name":              {"https://api:8443", "http://api/v1, api:9000/v1, api:9000, wss://api:8443/v1, (api)", "[model service]/v1, [model service]/v1, [model service], [model service]/v1, ([model service])"},
		"a short name before an @":  {"https://api:8443/v1", "https://api:8443/v1@2, api:8443/v1@2, api:8443@example.com, api@example.com", "[model service]@2, [model service]@2, api:8443@example.com, api@example.com"},
		"a short name elsewhere":    {"https://api:8443", `https://api.example.com/api?for=api#api, /srv/api/log, api/log, C:\api, api-gateway, api_key`, `https://api.example.com/api?for=api#api, /srv/api/log, api/log, C:\api, api-gateway, api_key`},
		"locally without a port":    {"http://localhost/v1", "HTTP://localhost/v1/chat, localhost:80, https://localhost/v1, http://localhost:3000/v1, localhost", "[model service]/chat, [model service], https://localhost/v1, http://localhost:3000/v1, localhost"},
		"locally in capitals":       {"http://LocalHost:11434", "localhost:11434, LOCALHOST:11434, localhost:3000", "[model service], [model service], localhost:3000"},
		"locally at the usual port": {"https://127.0.0.1:443", "https://127.0.0.1/v1, http://127.0.0.1/v1", "[model service]/v1, http://127.0.0.1/v1"},
		"a name of this computer":   {"http://llm.localhost:11434", "llm.localhost:11434, llm.localhost:3000", "[model service], llm.localhost:3000"},
		"no host":                   {"llm.example.internal/tenant", "nothing to hide", "nothing to hide"},
		"no address":                {"", "nothing to hide", "nothing to hide"},
		"not an address":            {"http://[::1", "nothing to hide", "nothing to hide"},
	} {
		t.Run(name, func(t *testing.T) {
			for provider, config := range map[string]ProviderConfig{
				"claude":  {Env: []string{}, ClaudeBaseURL: test.address},
				"codex":   {Env: []string{}, CodexBaseURL: test.address},
				"acp":     {Env: []string{}, ACPBaseURL: test.address},
				"setting": {Env: []string{"ANTHROPIC_BASE_URL=" + test.address}},
				"padded":  {Env: []string{"ANTHROPIC_BASE_URL= " + test.address + "\n"}},
			} {
				if got := config.withoutPrivateText(test.text); got != test.want {
					t.Errorf("%s: %q, want %q", provider, got, test.want)
				}
			}
		})
	}
}

func TestTheWholeAddressIsHiddenWhateverElseIsConfiguredForItsHost(t *testing.T) {
	const (
		text = "https://llm.example/private/tenant/v1, llm.example:8443/private/v1, LLM.example/v1"
		want = "[model service]/v1, [model service]/v1, [model service]/v1"
	)
	addresses := []string{"https://llm.example", "https://llm.example/private", "https://llm.example:9000/private/tenant/"}
	for first := range addresses {
		for _, step := range []int{1, 2} {
			in := func(place int) string { return addresses[(first+place*step)%len(addresses)] }
			for name, config := range map[string]ProviderConfig{
				"settings": {Env: []string{"ANTHROPIC_BASE_URL=" + in(0)}, CodexBaseURL: in(1), ClaudeBaseURL: in(2)},
				"definition": {Env: []string{"MODEL_PLACE=" + in(0)}, ACPBaseURL: in(1), ACPAgent: &acpagent.Definition{
					ModelAccess: &acpagent.ModelAccess{BaseURLEnv: "MODEL_PLACE", Upstream: in(2)},
				}},
			} {
				if got := config.withoutPrivateText(text); got != want {
					t.Errorf("%s with %s first, then %s: %q", name, in(0), in(1), got)
				}
			}
		}
	}
}

func TestPrivateTextThatOverlapsIsHiddenAsAWhole(t *testing.T) {
	config := ProviderConfig{ClaudeBaseURL: "https://llm.example/tenant", Workspace: "/srv/files", CodexBaseURL: "http://service:8000", ACPBaseURL: "http://key:9000", Env: []string{
		"LOGIN_TOKEN_URL=https://llm.example/tenant/secret-door", "FIRST_KEY=one-two-three", "SECOND_KEY=three-four-five", "PLAIN_TOKEN_HOST=llm.example", "HOME=/srv/files-of-the-seller",
	}}
	for text, want := range map[string]string{
		"open https://llm.example/tenant/secret-door/x": "open [key]/x",
		"open https://llm.example/tenant/v1":            "open [model service]/v1",
		"one-two-three-four-five":                       "[key]",
		"one-two-threeone-two-three":                    "[key][key]",
		"service:8000 has no /srv/files":                "[model service] has no [workspace]",
		"/srv/files-of-the-seller/notes":                "~/notes",
		"key:9000 or https://seller:pass@other.example": "[model service] or https://[key]@other.example",
		"stopped.https://llm.example/v1":                "stopped.[model service]/v1",
	} {
		once := config.withoutPrivateText(text)
		if once != want {
			t.Errorf("%q, want %q", once, want)
		}
		if again := config.withoutPrivateText(once); again != once {
			t.Errorf("%q became %q when it was cleaned again", once, again)
		}
	}
}

func TestAFailureOfAnyLengthIsCleaned(t *testing.T) {
	config := ProviderConfig{ClaudeBaseURL: "http://localhost:11434", Env: []string{"MODEL_TOKEN=sk-seller-0001"}}
	const longest = provideroutput.MaxDiagnosticBytes
	filled := strings.Repeat("localhost:11434 ", longest/16)
	for name, test := range map[string]struct{ text, want string }{
		"as long as it may be":        {filled, strings.Repeat("[model service] ", longest/16)},
		"a key at the end":            {filled[:longest-10] + " sk-seller-0001 refused", strings.Repeat("[model service] ", longest/16-1) + "localh"},
		"a key after a long silence":  {"refused" + strings.Repeat("\n", longest-14) + "sk-seller-0001", "refused" + strings.Repeat("\n", longest-15)},
		"many addresses in one word":  {strings.Repeat("localhost:11434,", longest/4), ""},
		"one word before a long list": {"refused " + strings.Repeat("localhost:11434,", longest/4), "refused"},
	} {
		if got := config.withoutPrivateText(test.text); got != test.want {
			t.Errorf("%s: %d characters became %d, want %d", name, len(test.text), len(got), len(test.want))
		}
	}
}

const signingKey = "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkq\nhkiG9w0BAQEFAASC\n-----END PRIVATE KEY-----"

func TestALongFailureNeverEndsWithPartOfAPrivateText(t *testing.T) {
	const longest, shop, tenant = provideroutput.MaxDiagnosticBytes, "/srv/seller files/spring shop", "https://llm.example/seller one/spring and summer shop"
	filled := strings.Repeat("wait ", longest)
	for name, test := range map[string]struct {
		config       ProviderConfig
		text, hidden string
	}{
		"a password of several words": {ProviderConfig{Env: []string{"SHOP_PASSWORD=correct horse battery staple"}}, "correct horse battery staple", "[key]"},
		"a key of several lines":      {ProviderConfig{Env: []string{"SIGNING_KEY=" + signingKey}}, signingKey, "[key]"},
		"keys that overlap":           {ProviderConfig{Env: []string{"FIRST_KEY=one two three", "SECOND_KEY=three four five"}}, "one two three four five", "[key]"},
		"two keys in one word":        {ProviderConfig{Env: []string{"FIRST_KEY=correct horse battery", "SECOND_KEY=staple of the shop"}}, "correct horse battery:staple of the shop", "[key]:[key]"},
		"a key after a login":         {ProviderConfig{Env: []string{"SHOP_PASSWORD=correct horse battery staple"}}, "ftp://seller:correct horse battery staple", "ftp://seller:[key]"},
		"a directory":                 {ProviderConfig{Env: []string{}, Workspace: shop}, shop, "[workspace]"},
		"a directory in another":      {ProviderConfig{Env: []string{"HOME=/srv/seller files"}, Workspace: shop}, shop, "[workspace]"},
		"an address":                  {ProviderConfig{Env: []string{}, Workspace: "/srv", ClaudeBaseURL: "https://llm.example/seller%20one/spring%20and%20summer%20shop"}, tenant, "[model service]"},
		"what is hidden already":      {ProviderConfig{Env: []string{}}, "[model service]", "[model service]"},
	} {
		t.Run(name, func(t *testing.T) {
			for kept := range len(test.text) + 2 {
				before := filled[:longest-kept-1] + " "
				want := before[:len(before)-1]
				if kept > len(test.text) {
					want = before + test.hidden
				}
				got := test.config.withoutPrivateText(before + test.text + " " + filled)
				if got != want {
					t.Fatalf("with %d of %d characters before the limit it ends with %q, want %q", kept, len(test.text), got[max(0, len(got)-60):], want[len(want)-60:])
				}
			}
		})
	}
}

func TestAKeyOfSeveralLinesThatLostItsBeginningIsNotShown(t *testing.T) {
	for name, key := range map[string]string{"lines": signingKey, "lines of another system": strings.ReplaceAll(signingKey, "\n", "\r\n"), "lines written over": strings.ReplaceAll(signingKey, "\n", "\r")} {
		config := ProviderConfig{Env: []string{"SIGNING_KEY=" + key}}
		rest := "\nThe client ended." + strings.Repeat(" ", provideroutput.MaxDiagnosticBytes-len(key)-18)
		for lost := 1; lost <= len(key); lost++ {
			var tail outputTail
			if _, err := tail.Write([]byte(key + rest + strings.Repeat("!", lost))); err != nil {
				t.Fatal(err)
			}
			got := strings.TrimSpace(strings.Trim(config.withoutPrivateText(tail.WholeLines()), "!"))
			if want := "The client ended."; got != want && got != "[key]\n"+want {
				t.Fatalf("%s: without its first %d characters the key is shown as %q", name, lost, got)
			}
		}
	}
}

func TestOnlyKeysAndPlacesOfTheSellerAreHidden(t *testing.T) {
	directory := t.TempDir()
	home, real, profile := filepath.Join(directory, "seller"), filepath.Join(directory, "volume"), filepath.Join(directory, "profile")
	if err := errors.Join(os.Mkdir(real, 0o700), os.Symlink(real, home)); err != nil {
		t.Fatal(err)
	}
	shop := filepath.Join(home, "shop")
	definition := &acpagent.Definition{
		Env: map[string]string{"SEARCH_API_KEY": "search-0005", "COLOR": "never-again"}, IsolatedEnv: map[string]string{"STORE_PASSWORD": "store-0006"},
		ModelAccess: &acpagent.ModelAccess{APIKeyEnv: "MODEL_LOGIN", BaseURLEnv: "MODEL_PLACE", Upstream: "https://upstream.example"},
	}
	config := ProviderConfig{Workspace: shop, ACPAPIKey: "sk-3", codexGatewayKey: "gateway-0004", ACPAgent: definition, Env: []string{
		"HOME=" + home, "USERPROFILE=" + profile, "ANTHROPIC_API_KEY=sk-seller-0001", "github_token=ghp-seller-0002", "KEYBOARD_LAYOUT=us", "EDITOR=visual-editor",
		"MODEL_LOGIN= m-7\n", "MODEL_PLACE= https://place.example\n", "FIRST_SECRET=shared-start", "SECOND_CREDENTIAL=shared-start-and-end",
		"PADDED_SECRET= padded-0008\n", "EMPTY_SECRET=         ", "SHORT_SECRET=   us   ",
	}}
	for text, want := range map[string]string{
		"sk-seller-0001, ghp-seller-0002, sk-3 and gateway-0004 are unused": "[key], [key], [key] and [key] are unused",
		"open " + shop + "/orders.csv and " + home + "/notes":               "open [workspace]/orders.csv and ~/notes",
		"open " + canonicalProspectivePath(home) + "/notes, " + profile:     "open ~/notes, ~",
		"m-7 at https://place.example/v1 or https://upstream.example/v1":    "[key] at [model service]/v1 or [model service]/v1",
		"shared-start-and-end or shared-start":                              "[key] or [key]",
		"search-0005 and store-0006 are used never-again":                   "[key] and [key] are used never-again",
		"padded-0008, us          and nothing":                              "[key], us          and nothing",
		"http://seller:p@ss@proxy:3128 and https://ghp0@example.com/x":      "http://[key]@proxy:3128 and https://[key]@example.com/x",
		"see https://example.com/me@home, https://example.com?to=me@home":   "see https://example.com/me@home, https://example.com?to=me@home",
		"the status of visual-editor in /usr/bin is unknown":                "the status of visual-editor in /usr/bin is unknown",
	} {
		if got := config.withoutPrivateText(text); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for text, config := range map[string]ProviderConfig{
		"open [workspace]/notes":       {Env: []string{}},
		"open " + directory + "/notes": {Env: []string{}, SessionIsolation: sessionsandbox.Config{Mode: "native"}},
	} {
		if got := config.withoutPrivateText("open " + directory + "/notes"); got != text {
			t.Errorf("without a workspace: %q, want %q", got, text)
		}
	}
}

func TestKeysAndPlacesOfAnOrderAreHidden(t *testing.T) {
	config := agentConfig(t, "https://llm.seller.example")
	config.SessionIsolation.TempRoot = ownTemporaryRoot(t)
	order, release, err := prepareIsolatedSession(t.Context(), config, isolationRun("conversation"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	agent, err := prepareAgent(order, order.Workspace, sellerModelKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(agent.gateway.Close)
	another, own := filepath.Join(config.SessionIsolation.Root, "another"), order.sandbox
	for text, want := range map[string]string{
		agent.gateway.Token() + " at " + agent.gateway.URL() + "/v1": "[key] at [model service]/v1",
		own.ToolHome() + "/.fixture, " + own.Workspace() + "/notes":  "~/.fixture, [workspace]/notes",
		own.Temp() + "/socket, " + another:                           "[temporary files]/socket, [sessions]/another",
	} {
		if got := agent.clean(text); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	for text, want := range map[string]string{
		"mkdir " + config.SessionIsolation.TempRoot + "/olns-1: no space": "mkdir [temporary files]/olns-1: no space",
		"mkdir " + another + ": no space":                                 "mkdir [sessions]/another: no space",
	} {
		if got := config.withoutPrivateText(text); got != want {
			t.Errorf("before the session is open: %q, want %q", got, want)
		}
	}
}

func TestAnErrorKeepsItsCauseWithoutPrivateText(t *testing.T) {
	config := ProviderConfig{Env: []string{"HOME=/home/seller"}}
	original := &openlinker.RuntimeHandlerError{Code: "PROVIDER_INCOMPLETE", Message: "see /home/seller/log", Retryable: true}
	result, err := config.outcomeWithoutPrivateText(openlinker.RuntimeResult{Status: "failed", Error: original}, fmt.Errorf("open /home/seller/notes: %w", fs.ErrNotExist))
	if !errors.Is(err, fs.ErrNotExist) || err.Error() != "open ~/notes: file does not exist" {
		t.Errorf("the error became %v", err)
	}
	if want := (openlinker.RuntimeHandlerError{Code: "PROVIDER_INCOMPLETE", Message: "see ~/log", Retryable: true}); result.Status != "failed" || *result.Error != want {
		t.Errorf("the result became %+v", result.Error)
	}
	if original.Message != "see /home/seller/log" {
		t.Error("the message of another owner was changed")
	}
	plain := errors.New("nothing private")
	if result, err := config.outcomeWithoutPrivateText(openlinker.RuntimeResult{Status: "success"}, plain); err != plain || result.Error != nil {
		t.Errorf("an ordinary outcome became %v %+v", err, result)
	}
	if result, err := config.outcomeWithoutPrivateText(openlinker.RuntimeResult{Status: "success"}, nil); err != nil || result.Status != "success" {
		t.Errorf("a success became %v %+v", err, result)
	}
}

func TestAKeyThatLostItsBeginningIsNotShown(t *testing.T) {
	const shown = 6
	rest := maxProviderDiagnosticBytes - shown - 1
	shortenClaudeWaits(t, 2*time.Second)
	for name, test := range map[string]struct{ words, ending string }{
		"client ends":       {"cannot continue", "exit 1\n"},
		"client stays idle": {"please run /login", "sleep 30\n"},
	} {
		t.Run(name, func(t *testing.T) {
			body := fmt.Sprintf("printf '%%s\\n' '%s' >&2\nyes '%s' | head -c %d >&2\n%s", privateKey, test.words, rest, test.ending)
			claudeFailureModes(t, func(t *testing.T, mode string) {
				outcome := runClaudeFailureFixture(t, mode, body, func(config *ProviderConfig, _ RunContext) {
					config.Env = append(hostEnvironment(*config), "ANTHROPIC_API_KEY="+privateKey)
				})
				message := fmt.Sprint(outcome.err)
				if outcome.err == nil && outcome.result.Error != nil {
					message = outcome.result.Error.Message
				}
				if !strings.Contains(message, test.words+"\n"+test.words) {
					t.Fatalf("the failure does not repeat what the client said: %s", message)
				}
				if end := privateKey[len(privateKey)-shown:]; strings.Contains(message, end) {
					t.Errorf("the failure shows the end of the key: %.300s", message)
				}
			})
		})
	}
}

func TestAnUnverifiedSandboxIsExplainedWithoutPrivateText(t *testing.T) {
	home := "/home/" + strings.Repeat("seller-", 100)
	config := ProviderConfig{Env: []string{"HOME=" + home}}
	result, err := config.outcomeWithoutPrivateText(unverifiedIsolation(t.Context(), &sandboxprobe.ViolationError{Violations: []string{"a command can read " + home + "/.codex"}}))
	if err != nil || result.Error == nil {
		t.Fatalf("no failure: %v %+v", err, result)
	}
	if strings.Contains(result.Error.Message, "seller") || !strings.Contains(result.Error.Message, "a command can read ~/.codex.") {
		t.Errorf("the message is %q", result.Error.Message)
	}
}

const (
	privateKey     = "seller-model-key-91c4"
	privateToken   = "seller-shop-token-7d2e"
	privateAddress = "https://LLM.seller.example/private-tenant"
)

func requireNothingPrivate(t *testing.T, config ProviderConfig, text string) {
	t.Helper()
	home := environmentValue(config.Env, "HOME")
	private := []string{privateKey[:8], privateToken[:8], "seller.example", "private-tenant", home, canonicalProspectivePath(home)}
	if !config.SessionIsolation.Enabled() {
		private = append(private, config.Workspace, canonicalProspectivePath(config.Workspace))
	}
	for _, value := range private {
		if strings.Contains(strings.ToLower(text), strings.ToLower(value)) {
			t.Errorf("the message reveals %q: %s", value, text)
		}
	}
}
