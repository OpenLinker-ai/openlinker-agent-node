package readonly

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/wirejson"
)

type nativeObject = map[string]any

func nativeKeys(m nativeObject, allowed string) bool {
	if m == nil {
		return false
	}
	for k := range m {
		if k == "" || strings.Contains(k, " ") || !strings.Contains(" "+allowed+" ", " "+k+" ") {
			return false
		}
	}
	return true
}

func oneObject(value any) nativeObject {
	items, ok := value.([]any)
	if !ok || len(items) != 1 {
		return nil
	}
	obj, _ := items[0].(nativeObject)
	return obj
}

func finalObject(value any, reasoning string) nativeObject {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	var final nativeObject
	for _, item := range items {
		obj, ok := item.(nativeObject)
		if !ok {
			return nil
		}
		if kind, _ := obj["type"].(string); kind != "" && strings.Contains(" "+reasoning+" ", " "+kind+" ") {
			continue
		}
		if final != nil {
			return nil
		}
		final = obj
	}
	return final
}

func servedModel(value any, requested string) bool {
	served, ok := value.(string)
	if !ok || requested == "" {
		return false
	}
	if served == requested {
		return true
	}
	release, ok := strings.CutPrefix(served, requested+"-")
	if !ok {
		return false
	}
	for _, layout := range []string{"20060102", time.DateOnly} {
		if _, err := time.Parse(layout, release); err == nil {
			return true
		}
	}
	return false
}

func nativeAnswer(provider, model string, raw []byte, limit int) (string, error) {
	var body nativeObject
	if !wirejson.Valid(raw) || json.Unmarshal(raw, &body) != nil || !servedModel(body["model"], model) ||
		body["error"] != nil || body["incomplete_details"] != nil || body["function_call"] != nil || body["tool_calls"] != nil {
		return "", errModel
	}
	var text nativeObject
	switch provider {
	case "codex":
		if body["object"] != "response" || body["status"] != "completed" ||
			body["background"] != nil && body["background"] != false || body["store"] != nil && body["store"] != false ||
			body["previous_response_id"] != nil || body["conversation"] != nil || body["tool_choice"] != nil && body["tool_choice"] != "auto" && body["tool_choice"] != "none" {
			return "", errModel
		}
		if items, ok := body["tools"].([]any); body["tools"] != nil && (!ok || len(items) != 0) {
			return "", errModel
		}
		msg := finalObject(body["output"], "reasoning")
		if !nativeKeys(msg, "type id status role content phase") || msg["type"] != "message" || msg["status"] != "completed" || msg["role"] != "assistant" || msg["phase"] != nil && msg["phase"] != "final_answer" {
			return "", errModel
		}
		text = oneObject(msg["content"])
		if !nativeKeys(text, "text type annotations logprobs") || text["type"] != "output_text" {
			return "", errModel
		}
		if a, present := text["annotations"]; present {
			if items, ok := a.([]any); !ok || len(items) != 0 {
				return "", errModel
			}
		}
	case "claude":
		if body["role"] != "assistant" || body["type"] != "message" || body["stop_reason"] != "end_turn" || body["container"] != nil {
			return "", errModel
		}
		text = finalObject(body["content"], "thinking redacted_thinking")
		if !nativeKeys(text, "type text citations") || text["type"] != "text" || text["citations"] != nil {
			return "", errModel
		}
	default:
		return "", errModel
	}
	value, ok := text["text"].(string)
	if !ok || !validTextLimit(value, limit) {
		return "", errModel
	}
	return value, nil
}

func nativeDirectives(cfg Config, raw []byte, prompt, dir string) (string, error) {
	var input nativeObject
	if !wirejson.Valid(raw) || len(raw) > 1<<20 || json.Unmarshal(raw, &input) != nil || input["model"] != cfg.Model || input["stream"] != true {
		return "", errRequest
	}
	tools, ok := input["tools"].([]any)
	if !ok {
		return "", errRequest
	}
	n := cfg.Native
	blocks := []string{}
	original := 0
	absorb := func(raw any, kind string) bool {
		values, ok := raw.([]any)
		if !ok {
			return false
		}
		for _, v := range values {
			b, ok := v.(nativeObject)
			if !ok || b["type"] != kind {
				return false
			}
			txt, ok := b["text"].(string)
			if !ok || txt == "" {
				return false
			}
			if strings.TrimSpace(txt) == strings.TrimSpace(n.Instructions) {
				original++
				blocks = append(blocks, n.Instructions)
			} else if !strings.HasPrefix(txt, "x-anthropic-billing-header:") {
				blocks = append(blocks, strings.ReplaceAll(txt, dir, "/workspace"))
			}
		}
		return true
	}
	switch n.Provider {
	case "codex":
		if !nativeKeys(input, "model stream input tools tool_choice parallel_tool_calls reasoning store include prompt_cache_key client_metadata") || input["store"] != false {
			return "", errRequest
		}
		seen := map[string]bool{}
		for _, item := range tools {
			spec, ok := item.(nativeObject)
			name, _ := spec["name"].(string)
			if !ok || seen[name] || !(name == "message_user" && spec["type"] == "namespace" || name == "view_image" && spec["type"] == "function") {
				return "", errRequest
			}
			seen[name] = true
		}
		all, ok := input["input"].([]any)
		if !ok || len(all) < 2 || len(all) > 8 {
			return "", errRequest
		}
		environment := false
		for i, item := range all {
			m, _ := item.(nativeObject)
			if m["type"] != "message" || !nativeKeys(m, "type id role content") {
				return "", errRequest
			}
			if m["role"] == "developer" && i < len(all)-1 && !environment {
				if !absorb(m["content"], "input_text") {
					return "", errRequest
				}
				continue
			}
			part := oneObject(m["content"])
			text, ok := part["text"].(string)
			if m["role"] != "user" || !ok || part["type"] != "input_text" || !nativeKeys(part, "type text") {
				return "", errRequest
			}
			if i == len(all)-1 {
				if text != prompt {
					return "", errRequest
				}
			} else if !environment && strings.HasPrefix(text, "<environment_context>") && strings.Contains(text, dir) && strings.HasSuffix(strings.TrimSpace(text), "</environment_context>") {
				environment = true
			} else {
				return "", errRequest
			}
		}
	case "claude":
		if !nativeKeys(input, "model messages system tools metadata max_tokens thinking context_management output_config stream") || len(tools) != 0 || !absorb(input["system"], "text") {
			return "", errRequest
		}
		m := oneObject(input["messages"])
		part := oneObject(m["content"])
		if !nativeKeys(m, "role content") || m["role"] != "user" || part["type"] != "text" || part["text"] != prompt || !nativeKeys(part, "type text cache_control") {
			return "", errRequest
		}
	default:
		return "", errRequest
	}
	if original != 1 || len(blocks) < 2 {
		return "", errRequest
	}
	return strings.Join(blocks, "\n\n"), nil
}

func nativePrompt(provider string, payload completion) (string, error) {
	if len(payload.Messages) == 0 {
		return "", errRequest
	}
	pieces, ok := payload.Messages[len(payload.Messages)-1].Content.([]part)
	if !ok || len(pieces) == 0 || pieces[0].Type != "text" {
		return "", errRequest
	}
	info := nativeObject{"input": map[string]string{"message": pieces[0].Text}}
	if len(pieces) > 1 {
		info["materials"] = len(pieces) - 1
	}
	raw, err := json.Marshal(info)
	if err != nil {
		return "", errRequest
	}
	return agentprompt.RuntimePrefix(provider) + string(raw), nil
}

func nativePayload(cfg Config, payload completion, directives, prompt string) (string, []byte, error) {
	n := cfg.Native
	route, kind, items, system := "/responses", "input_text", "input", "instructions"
	data := nativeObject{"model": cfg.Model}
	if n.Provider == "claude" {
		route, kind, items, system = "/messages", "text", "messages", "system"
		data["max_tokens"] = 16384
	} else {
		data["store"] = false
	}
	history := make([]message, 0, len(payload.Messages))
	for _, entry := range payload.Messages[:len(payload.Messages)-1] {
		switch entry.Role {
		case "system":
			directives += "\n\n" + entry.Content.(string)
		case "user", "assistant":
			history = append(history, entry)
		default:
			return "", nil, errRequest
		}
	}
	parts := []nativeObject{{"type": kind, "text": prompt}}
	pieces := payload.Messages[len(payload.Messages)-1].Content.([]part)
	for _, piece := range pieces[1:] {
		if piece.Type == "text" {
			parts = append(parts, nativeObject{"type": kind, "text": piece.Text})
			continue
		}
		if piece.Type != "image_url" || piece.Image == nil {
			return "", nil, errRequest
		}
		raw, ok := strings.CutPrefix(piece.Image.URL, "data:image/png;base64,")
		if !ok || raw == "" {
			return "", nil, errRequest
		}
		if n.Provider == "claude" {
			parts = append(parts, nativeObject{"type": "image", "source": nativeObject{"type": "base64", "media_type": "image/png", "data": raw}})
		} else {
			parts = append(parts, nativeObject{"type": "input_image", "image_url": piece.Image.URL})
		}
	}
	data[items] = append(history, message{Role: "user", Content: parts})
	data[system] = directives
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(data) != nil {
		return "", nil, errRequest
	}
	return route, out.Bytes(), nil
}
