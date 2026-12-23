package servicehost

import (
	"strings"
	"testing"
)

func TestParseEnvironmentKeepsLiteralValuesInOrder(t *testing.T) {
	raw := "# first line\n\n   \nOPENLINKER_URL=https://core.example\r\nARGS=[\"a\",\"b c\"]\nEMPTY=\nPADDED= kept \nEQUALS=a=b=c\n"
	environment, err := ParseEnvironment([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"OPENLINKER_URL": "https://core.example",
		"ARGS":           `["a","b c"]`,
		"EMPTY":          "",
		"PADDED":         " kept ",
		"EQUALS":         "a=b=c",
	}
	if got := strings.Join(environment.Keys(), ","); got != "OPENLINKER_URL,ARGS,EMPTY,PADDED,EQUALS" {
		t.Fatalf("keys = %s", got)
	}
	for key, value := range want {
		got, ok := environment.Lookup(key)
		if !ok || got != value {
			t.Fatalf("%s = %q (%v), want %q", key, got, ok, value)
		}
	}
	if _, ok := environment.Lookup("MISSING"); ok {
		t.Fatal("missing key reported as present")
	}
}

func TestParseEnvironmentRejectsAmbiguousLinesWithoutEchoingValues(t *testing.T) {
	const canary = "synthetic-secret-canary"
	for name, raw := range map[string]string{
		"missing separator":   "OPENLINKER_AGENT_TOKEN " + canary + "\n",
		"export prefix":       "export OPENLINKER_AGENT_TOKEN=" + canary + "\n",
		"leading whitespace":  " OPENLINKER_AGENT_TOKEN=" + canary + "\n",
		"space before equals": "OPENLINKER_AGENT_TOKEN =" + canary + "\n",
		"key starts digit":    "1TOKEN=" + canary + "\n",
		"empty key":           "=" + canary + "\n",
		"duplicate key":       "OPENLINKER_AGENT_TOKEN=" + canary + "\nOPENLINKER_AGENT_TOKEN=" + canary + "\n",
		"double quoted":       "OPENLINKER_AGENT_TOKEN=\"" + canary + "\"\n",
		"single quoted":       "OPENLINKER_AGENT_TOKEN='" + canary + "'\n",
		"nul byte":            "OPENLINKER_AGENT_TOKEN=" + canary + "\x00\n",
		"invalid utf8":        "OPENLINKER_AGENT_TOKEN=" + canary + "\xff\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseEnvironment([]byte("OPENLINKER_URL=https://core.example\n" + raw))
			if err == nil {
				t.Fatal("ambiguous line accepted")
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error echoed a value: %v", err)
			}
			if !strings.Contains(err.Error(), "line 2") && !strings.Contains(err.Error(), "line 3") {
				t.Fatalf("error does not name the line: %v", err)
			}
		})
	}
}

func TestParseEnvironmentRejectsOversizedInput(t *testing.T) {
	raw := "A=" + strings.Repeat("x", maximumEnvironmentBytes)
	if _, err := ParseEnvironment([]byte(raw)); err == nil {
		t.Fatal("oversized environment accepted")
	}
}

func TestValidateNameRejectsUnsafeNames(t *testing.T) {
	for _, name := range []string{"", "-lead", "trail-", "UPPER", "has space", "dot.name", "under_score", "../escape", "a/b", strings.Repeat("a", 33), "名字"} {
		if err := ValidateName(name); err == nil {
			t.Fatalf("unsafe name %q accepted", name)
		}
	}
	for _, name := range []string{"a", "agent-1", "0", strings.Repeat("a", 32), "claude-review"} {
		if err := ValidateName(name); err != nil {
			t.Fatalf("valid name %q rejected: %v", name, err)
		}
	}
}
