package providertest

import (
	"encoding/json"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
)

func TestNextOriginalEvidenceRejectsUserImitation(t *testing.T) {
	for _, p := range []string{"claude", "codex"} {
		t.Run(p, func(t *testing.T) {
			const original = "fixture original"
			for _, variant := range []string{"accepted", "duplicate", "user", "no-prefix", "different-model", "tool", "input-only"} {
				task, role := "fixture work", "developer"
				prefix := agentprompt.RuntimePrefix(p)
				instruction := original
				if variant == "duplicate" || variant == "user" {
					task += original
				}
				if variant == "user" {
					instruction = ""
				}
				if variant == "no-prefix" {
					prefix = ""
				}
				if variant == "tool" {
					role = "tool"
				}
				if variant == "input-only" {
					instruction = ""
					task += original
				}
				message := map[string]any{"role": "user", "content": []map[string]string{{"type": "text", "text": prefix + task}}}
				payload := map[string]any{"model": "fixture"}
				if variant == "different-model" {
					payload["model"] = "other"
				}
				if p == "codex" {
					payload["input"] = []any{map[string]any{"role": role, "content": []map[string]string{{"type": "input_text", "text": instruction}}}, message}
				} else {
					if variant == "tool" {
						role = "tool"
					} else {
						role = "text"
					}
					payload["system"] = []map[string]string{{"type": role, "text": instruction}}
					payload["messages"] = []any{message}
				}
				raw, _ := json.Marshal(payload)
				if originalRequest(raw, p, "fixture", original) != (variant == "accepted") {
					t.Errorf("wrong %s classification", variant)
				}
			}
		})
	}
}
