package readonly

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/wirejson"
)

type nullOnly struct{}

func (*nullOnly) UnmarshalJSON(raw []byte) error {
	if string(raw) != "null" {
		return errModel
	}
	return nil
}

type emptyToolCalls struct{}

func (*emptyToolCalls) UnmarshalJSON(raw []byte) error {
	var calls []json.RawMessage
	if json.Unmarshal(raw, &calls) != nil || len(calls) != 0 {
		return errModel
	}
	return nil
}

func legacyModelFixture(ctx context.Context, cfg Config, channel string) (*Client, error) {
	c, err := openStore(ctx, cfg, channel)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := c.exchange(probe, http.MethodGet, "/models/"+cfg.Model, nil, 64<<10)
	fields, ok := wirejson.Fields(raw)
	var model string
	if err != nil || !ok || json.Unmarshal(fields["id"], &model) != nil || model != cfg.Model {
		return nil, errConfig
	}
	for name, value := range fields {
		if strings.EqualFold(name, "error") && string(value) != "null" {
			return nil, errConfig
		}
	}

	c.infer = func(ctx context.Context, payload completion, outputLimit int) (string, error) {
		body, err := json.Marshal(payload)
		if err != nil || ctx.Err() != nil {
			return "", errRequest
		}
		raw, err := c.exchange(ctx, "POST", "/chat/completions", body, 256<<10)
		if err != nil {
			return "", err
		}
		var response struct {
			Error   nullOnly `json:"error"`
			Choices []struct {
				Finish  string `json:"finish_reason"`
				Message struct {
					Role     string         `json:"role"`
					Content  string         `json:"content"`
					Calls    emptyToolCalls `json:"tool_calls"`
					Function nullOnly       `json:"function_call"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(raw, &response) != nil || len(response.Choices) != 1 || response.Choices[0].Finish != "stop" {
			return "", errModel
		}
		m := response.Choices[0].Message
		if m.Role != "assistant" || !validTextLimit(m.Content, outputLimit) || ctx.Err() != nil {
			return "", errModel
		}
		return m.Content, nil
	}
	return c, nil
}
