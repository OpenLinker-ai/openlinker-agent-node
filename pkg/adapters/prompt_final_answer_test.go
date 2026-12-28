package adapters

import (
	"strings"
	"testing"
)

func TestBuildPromptRequiresOnlyEndUserAnswer(t *testing.T) {
	prompt := buildPrompt("Claude Code", RunContext{Input: "acknowledge"})
	for _, phrase := range []string{
		"Return only the answer intended for the end user.",
		"Do not include internal analysis, scratch work, deliberation, tool narration, or a plan.",
		"Follow a request for a short acknowledgement exactly.",
	} {
		if !strings.Contains(prompt, phrase) {
			t.Fatalf("prompt missing %q: %s", phrase, prompt)
		}
	}
}
