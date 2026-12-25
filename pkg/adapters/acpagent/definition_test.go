package acpagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func sample(change func(map[string]any)) []byte {
	value := map[string]any{
		"id": "sample-agent", "name": "Sample Agent", "command": "sample", "args": []string{"acp"},
		"model_args": []string{"--model={model}"}, "version_args": []string{"--version"}, "minimum_version": "1.2.3",
		"install_hint": "brew install sample", "auth_method_id": "api-key", "env": map[string]string{"SAMPLE_TELEMETRY": "off"}, "isolated_env": map[string]string{"SAMPLE_TRUST": "yes"},
		"model_access": map[string]any{
			"api_key_env": "SAMPLE_API_KEY", "base_url_env": "SAMPLE_BASE_URL", "upstream": "https://api.sample.example/v1",
			"auth_header": "Authorization", "auth_scheme": "Bearer", "auth_errors": []string{"invalid_api_key"}, "usage_errors": []string{"insufficient_quota"},
			"routes": []map[string]string{{"method": "POST", "path": "/chat/completions"}, {"method": "GET", "path": "/models"}},
		},
	}
	if change != nil {
		change(value)
	}
	raw, _ := json.Marshal(value)
	return raw
}

func access(change func(map[string]any)) func(map[string]any) {
	return func(value map[string]any) { change(value["model_access"].(map[string]any)) }
}

func set(name string, field any) func(map[string]any) {
	return func(value map[string]any) { value[name] = field }
}

func TestBuiltinAgentsUseTheSameFormat(t *testing.T) {
	if got := Names(); !reflect.DeepEqual(got, []string{"gemini"}) {
		t.Fatalf("built-in agents %v", got)
	}
	gemini, err := Builtin("gemini")
	if err != nil {
		t.Fatal(err)
	}
	if gemini.Command != "gemini" || !reflect.DeepEqual(gemini.Args, []string{"--acp"}) || gemini.ModelAccess.Upstream != "https://generativelanguage.googleapis.com" || len(gemini.ModelAccess.Routes) != 3 || !reflect.DeepEqual(gemini.ModelAccess.AuthErrors, []string{"API_KEY_INVALID"}) ||
		len(gemini.Env) != 0 || !reflect.DeepEqual(gemini.IsolatedEnv, map[string]string{"GEMINI_CLI_TRUST_WORKSPACE": "true"}) {
		t.Fatalf("definition %+v", gemini)
	}
	raw, err := builtins.ReadFile("agents/gemini.json")
	if err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(t.TempDir(), "gemini.json")
	if err := os.WriteFile(custom, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if loaded, err := Load(custom); err != nil || !reflect.DeepEqual(loaded, gemini) {
		t.Fatalf("the same file loaded differently: %+v %v", loaded, err)
	}
	if _, err := Builtin("unknown"); err == nil || !strings.Contains(err.Error(), "gemini") {
		t.Fatalf("unknown agent: %v", err)
	}
}

func TestParseKeepsEveryField(t *testing.T) {
	got, err := Parse(sample(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := Definition{
		ID: "sample-agent", Name: "Sample Agent", Command: "sample", Args: []string{"acp"}, ModelArgs: []string{"--model={model}"},
		VersionArgs: []string{"--version"}, MinimumVersion: "1.2.3", InstallHint: "brew install sample", AuthMethodID: "api-key",
		Env: map[string]string{"SAMPLE_TELEMETRY": "off"}, IsolatedEnv: map[string]string{"SAMPLE_TRUST": "yes"},
		ModelAccess: &ModelAccess{
			APIKeyEnv: "SAMPLE_API_KEY", BaseURLEnv: "SAMPLE_BASE_URL", Upstream: "https://api.sample.example/v1",
			AuthHeader: "Authorization", AuthScheme: "Bearer", AuthErrors: []string{"invalid_api_key"}, UsageErrors: []string{"insufficient_quota"},
			Routes: []Route{{Method: "POST", Path: "/chat/completions"}, {Method: "GET", Path: "/models"}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	minimal, err := Parse([]byte(`{"id":"local","name":"Local","command":"/opt/local/agent"}`))
	if err != nil || minimal.ModelAccess != nil {
		t.Fatalf("minimal definition %+v %v", minimal, err)
	}
}

func TestAnAnswerOfTheModelServiceMeansTheSameEverywhere(t *testing.T) {
	access := &ModelAccess{AuthErrors: []string{"invalid_api_key"}, UsageErrors: []string{"insufficient_quota"}}
	for _, test := range []struct {
		access *ModelAccess
		status int64
		text   string
		want   Meaning
	}{
		{access, 401, "", KeyRefused}, {access, 403, "", KeyRefused}, {access, 400, `{"code":"invalid_api_key"}`, KeyRefused}, {access, 500, "invalid_api_key", KeyRefused},
		{access, 402, "", UsageLimited}, {access, 429, "", UsageLimited}, {access, 400, `{"code":"insufficient_quota"}`, UsageLimited}, {access, 503, "insufficient_quota", UsageLimited},
		{access, 500, "", Unavailable}, {access, 503, "overloaded", Unavailable}, {access, 529, "", Unavailable}, {access, 599, "", Unavailable},
		{access, 400, "bad input", Unexplained}, {access, 404, "", Unexplained}, {access, 499, "", Unexplained}, {access, 600, "", Unexplained}, {access, -32603, "", Unexplained}, {access, 0, "", Unexplained},
		{nil, 401, "", KeyRefused}, {nil, 429, "", UsageLimited}, {nil, 503, "", Unavailable}, {nil, 400, "invalid_api_key", Unexplained},
	} {
		if got := test.access.Meaning(test.status, test.text); got != test.want {
			t.Errorf("%d %q means %q, want %q", test.status, test.text, got, test.want)
		}
	}
}

func TestParseRejectsMistakesAndNamesTheField(t *testing.T) {
	for name, test := range map[string]struct {
		raw   []byte
		field string
	}{
		"unknown field":            {sample(set("comand", "x")), "comand"},
		"unknown nested field":     {sample(access(set("api_key", "secret-value"))), "api_key"},
		"wrong type":               {sample(set("args", "acp")), "args"},
		"trailing data":            {append(sample(nil), []byte(` {}`)...), "one JSON object"},
		"not an object":            {[]byte(`[]`), "JSON"},
		"missing id":               {sample(set("id", "")), "id"},
		"unsafe id":                {sample(set("id", "../gemini")), "id"},
		"missing name":             {sample(set("name", " ")), "name"},
		"multi-line name":          {sample(set("name", "A\nB")), "name"},
		"missing command":          {sample(set("command", "")), "command"},
		"relative command":         {sample(set("command", "./bin/agent")), "command"},
		"command with arguments":   {sample(set("command", "agent --acp")), "command"},
		"argument with newline":    {sample(set("args", []string{"a\nb"})), "args"},
		"too many arguments":       {sample(set("args", make([]string, 65))), "args"},
		"model without slot":       {sample(set("model_args", []string{"--model"})), "model_args"},
		"two model slots":          {sample(set("model_args", []string{"{model}", "{model}"})), "model_args"},
		"unparsable minimum":       {sample(set("minimum_version", "latest")), "minimum_version"},
		"minimum without command":  {sample(set("version_args", nil)), "version_args"},
		"loader hook":              {sample(set("env", map[string]string{"NODE_OPTIONS": "--require=x"})), "env.NODE_OPTIONS"},
		"linker hook":              {sample(set("env", map[string]string{"LD_PRELOAD": "x"})), "env.LD_PRELOAD"},
		"macOS linker hook":        {sample(set("env", map[string]string{"DYLD_INSERT_LIBRARIES": "x"})), "env.DYLD_INSERT_LIBRARIES"},
		"home override":            {sample(set("env", map[string]string{"HOME": "/x"})), "env.HOME"},
		"path override":            {sample(set("env", map[string]string{"PATH": "/x"})), "env.PATH"},
		"proxy override":           {sample(set("env", map[string]string{"https_proxy": "http://x"})), "env.https_proxy"},
		"platform variable":        {sample(set("env", map[string]string{"OPENLINKER_AGENT_TOKEN": "x"})), "env.OPENLINKER_AGENT_TOKEN"},
		"invalid name":             {sample(set("env", map[string]string{"A-B": "x"})), "env"},
		"invalid value":            {sample(set("env", map[string]string{"A": "x\x00y"})), "env.A"},
		"key in env":               {sample(set("env", map[string]string{"SAMPLE_API_KEY": "secret-value"})), "env.SAMPLE_API_KEY"},
		"loader hook in isolation": {sample(set("isolated_env", map[string]string{"NODE_OPTIONS": "--require=x"})), "isolated_env.NODE_OPTIONS"},
		"key in isolation":         {sample(set("isolated_env", map[string]string{"SAMPLE_API_KEY": "secret-value"})), "isolated_env.SAMPLE_API_KEY"},
		"variable set twice":       {sample(set("isolated_env", map[string]string{"SAMPLE_TELEMETRY": "on"})), "isolated_env.SAMPLE_TELEMETRY"},
		"missing key variable":     {sample(access(set("api_key_env", ""))), "model_access.api_key_env"},
		"reserved key variable":    {sample(access(set("api_key_env", "PATH"))), "model_access.api_key_env"},
		"missing address variable": {sample(access(set("base_url_env", ""))), "model_access.base_url_env"},
		"same variable":            {sample(access(set("base_url_env", "SAMPLE_API_KEY"))), "model_access.base_url_env"},
		"plain http":               {sample(access(set("upstream", "http://api.sample.example"))), "model_access.upstream"},
		"credentials in address":   {sample(access(set("upstream", "https://user:secret-value@api.sample.example"))), "model_access.upstream"},
		"query in address":         {sample(access(set("upstream", "https://api.sample.example?key=secret-value"))), "model_access.upstream"},
		"parent path in address":   {sample(access(set("upstream", "https://api.sample.example/a/../b"))), "model_access.upstream"},
		"no header":                {sample(access(set("auth_header", ""))), "model_access.auth_header"},
		"framing header":           {sample(access(set("auth_header", "Content-Length"))), "model_access.auth_header"},
		"invalid header":           {sample(access(set("auth_header", "X Key"))), "model_access.auth_header"},
		"invalid scheme":           {sample(access(set("auth_scheme", "Bearer x"))), "model_access.auth_scheme"},
		"short error text":         {sample(access(set("auth_errors", []string{"no"}))), "model_access.auth_errors"},
		"blank error text":         {sample(access(set("usage_errors", []string{"      "}))), "model_access.usage_errors"},
		"no routes":                {sample(access(set("routes", []any{}))), "model_access.routes"},
		"other method":             {sample(access(set("routes", []map[string]string{{"method": "DELETE", "path": "/models"}}))), "model_access.routes[0]"},
		"relative route":           {sample(access(set("routes", []map[string]string{{"method": "POST", "path": "models"}}))), "model_access.routes[0]"},
		"route with parent":        {sample(access(set("routes", []map[string]string{{"method": "POST", "path": "/a/../b"}}))), "model_access.routes[0]"},
		"route with query":         {sample(access(set("routes", []map[string]string{{"method": "POST", "path": "/a?b"}}))), "model_access.routes[0]"},
		"route for everything":     {sample(access(set("routes", []map[string]string{{"method": "POST", "path": "/*"}}))), "model_access.routes[0]"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(test.raw)
			if err == nil || !strings.Contains(err.Error(), test.field) || strings.Contains(err.Error(), "secret-value") {
				t.Fatalf("error %v, want it to name %s", err, test.field)
			}
		})
	}
}

func TestUpstreamAllowsPlainHTTPOnlyOnThisComputer(t *testing.T) {
	for raw, valid := range map[string]bool{
		"https://api.example.com": true, "https://api.example.com:8443/base": true, "https://10.0.0.8": true,
		"http://127.0.0.1:11434": true, "http://localhost:8080/v1": true, "http://[::1]:9000": true,
		"http://10.0.0.8": false, "http://localhost.example.com": false, "ftp://127.0.0.1": false, "https://": false,
		"https://api.example.com/": true, "https://api.example.com#x": false, "https://api.example.com/a//b": false,
		"https://api.example.com/%2e%2e": false, "https://api.example.com/a b": false,
	} {
		if _, err := ParseUpstream(raw); (err == nil) != valid {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestLoadAcceptsOnlyAPrivateRegularFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "agent.json")
	if err := os.WriteFile(path, sample(nil), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	for name, candidate := range map[string]string{"relative": "agent.json", "missing": path + ".missing", "directory": directory} {
		if _, err := Load(candidate); err == nil {
			t.Fatalf("%s path was accepted", name)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o666); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("a file others can change was accepted: %v", err)
		}
	}
	large := filepath.Join(directory, "large.json")
	if err := os.WriteFile(large, []byte(strings.Repeat(" ", maxDefinitionBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(large); err == nil {
		t.Fatal("an oversized file was accepted")
	}
}

func TestModelArguments(t *testing.T) {
	definition, err := Parse(sample(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := definition.ModelArguments(""); err != nil || len(got) != 0 {
		t.Fatalf("no model: %v %v", got, err)
	}
	if got, err := definition.ModelArguments("vendor/model-1.5:fast"); err != nil || !reflect.DeepEqual(got, []string{"--model=vendor/model-1.5:fast"}) {
		t.Fatalf("model: %v %v", got, err)
	}
	for _, unsafe := range []string{"--yolo", "a b", "a\nb", strings.Repeat("m", 201)} {
		if _, err := definition.ModelArguments(unsafe); err == nil {
			t.Fatalf("accepted model %q", unsafe)
		}
	}
	definition.ModelArgs = nil
	if _, err := definition.ModelArguments("model"); err == nil || !strings.Contains(err.Error(), "model_args") {
		t.Fatalf("a model without a way to select it: %v", err)
	}
}

func TestVersionRequirement(t *testing.T) {
	definition, err := Parse(sample(nil))
	if err != nil {
		t.Fatal(err)
	}
	for output, want := range map[string]string{"1.2.3\n": "1.2.3", "sample 1.10.0 (build 7)\n": "1.10.0", "v2.0.0": "2.0.0"} {
		if got, err := definition.CheckVersion(output); err != nil || got != want {
			t.Errorf("%q: %q %v", output, got, err)
		}
	}
	for _, output := range []string{"1.2.2", "0.9.9", "1.3.0-preview.1", "unknown", ""} {
		if _, err := definition.CheckVersion(output); err == nil || !strings.Contains(err.Error(), "1.2.3") || !strings.Contains(err.Error(), "brew install sample") {
			t.Errorf("%q: %v", output, err)
		}
	}
	definition.MinimumVersion = ""
	if got, err := definition.CheckVersion("anything"); err != nil || got != "" {
		t.Fatalf("no requirement: %q %v", got, err)
	}
}
