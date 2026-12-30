package readonly

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type Request struct {
	Principal string
	Attempt   openlinker.RuntimeAttemptIdentity
	Session   *openlinker.RuntimeFreshSession
	Input     any
	Child     bool
	Confirm   func(context.Context, string, string) error
	Receive   func(context.Context, func(context.Context, openlinker.RuntimeReadOnlyInput, int64, []byte) error) error
}

type message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type imageURL struct {
	URL string `json:"url"`
}

type part struct {
	Type  string    `json:"type"`
	Text  string    `json:"text,omitempty"`
	Image *imageURL `json:"image_url,omitempty"`
}

type completion struct {
	Model    string    `json:"model"`
	Messages []message `json:"messages"`
	Store    bool      `json:"store"`
	Stream   bool      `json:"stream"`
}

const (
	sessionTextLimit  = 4000
	childSummaryLimit = 16000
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

func validText(text string) bool {
	return validTextLimit(text, sessionTextLimit)
}

func validTextLimit(text string, limit int) bool {
	return strings.TrimSpace(text) != "" && !strings.ContainsRune(text, 0) && utf8.ValidString(text) && utf8.RuneCountInString(text) <= limit
}

func (r Request) validate(c Config) (string, bool) {
	a := r.Attempt
	if strings.TrimSpace(r.Principal) == "" || a.RunID == "" || a.AttemptID == "" || a.FencingToken <= 0 || a.NodeID == "" || a.AgentID == "" || a.WorkerID == "" || a.LeaseID == "" || a.RuntimeSessionID == "" {
		return "", false
	}
	var input map[string]any
	switch v := r.Input.(type) {
	case map[string]any:
		input = v
	case openlinker.RuntimeJSONMap:
		input = v
	default:
		return "", false
	}
	if r.Child {
		if !c.Child || r.Session != nil {
			return "", false
		}
	} else {
		s := r.Session
		if !c.Fresh || s == nil || r.Confirm == nil || s.PolicyVersion < 1 || !opaqueID.MatchString(s.RootRef) ||
			!opaqueID.MatchString(s.IsolationRef) || !opaqueID.MatchString(s.TurnRef) || !opaqueID.MatchString(s.AudienceRef) ||
			len(s.History) > 20 || len(s.History)%2 != 0 {
			return "", false
		}
		total := 0
		for i, m := range s.History {
			total += len(m.Text)
			if !validText(m.Text) || total > 64<<10 || i%2 == 0 && m.Role != "user" || i%2 != 0 && m.Role != "assistant" {
				return "", false
			}
		}
		if len(s.Inputs) > 0 {
			return "", c.Files && r.Receive != nil && len(input) == 0 && validInputs(s.Inputs)
		}
	}
	text, ok := input["message"].(string)
	return text, len(input) == 1 && ok && validText(text)
}

func (c *Client) Execute(ctx context.Context, r Request) (string, error) {
	if c == nil || ctx.Err() != nil {
		return "", errRequest
	}
	text, ok := r.validate(c.config)
	if !ok {
		return "", errRequest
	}
	root, err := c.openRoot()
	if err != nil {
		return "", errConfig
	}
	defer root.Close()
	payload := completion{Model: c.config.Model}
	outputLimit := sessionTextLimit
	if r.Child {
		outputLimit = childSummaryLimit
		payload.Messages = append(payload.Messages, message{Role: "system", Content: "Return only plain text with at most " + strconv.Itoa(outputLimit) + " Unicode characters."})
	}
	pieces := []part{{Type: "text", Text: text}}
	if s := r.Session; s != nil {
		proof := c.fingerprint(c.channel, c.config.BaseURL, c.config.Model, digest([]byte(c.key)), r.Attempt.AgentID, r.Attempt.NodeID, r.Principal,
			s.RootRef, s.IsolationRef, strconv.FormatInt(s.PolicyVersion, 10))
		if r.Confirm(ctx, proof, c.channel) != nil || ctx.Err() != nil {
			return "", errRequest
		}
		for _, m := range s.History {
			payload.Messages = append(payload.Messages, message{Role: m.Role, Content: m.Text})
		}
		if len(s.Inputs) > 0 {
			pieces, err = c.receiveInputs(ctx, root, r, proof)
			if err != nil {
				return "", errReceipt
			}
		}
	}
	payload.Messages = append(payload.Messages, message{Role: "user", Content: pieces})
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

func Protected(run openlinker.RuntimeContext) bool {
	return run.FreshSession() != nil || run.IsDelegatedBatchChild()
}

func (c *Client) Handle(ctx context.Context, run openlinker.RuntimeContext) (openlinker.RuntimeResult, error) {
	if c == nil || run.Authority == nil || run.Authority.ExecutionProfile != "standard" || run.RunID != run.AttemptIdentity.RunID || run.AgentID != run.AttemptIdentity.AgentID || run.CanDelegateBatch() {
		return openlinker.RuntimeResult{}, errRequest
	}
	result, err := c.Execute(ctx, Request{
		Principal: run.Authority.PrincipalScopeID, Attempt: run.AttemptIdentity,
		Session: run.FreshSession(), Input: run.Input, Child: run.IsDelegatedBatchChild(),
		Confirm: run.ConfirmSessionStart, Receive: run.ReceiveReadOnlyInputs,
	})
	if err != nil {
		return openlinker.RuntimeResult{}, err
	}
	return openlinker.RuntimeResult{Status: "success", Output: map[string]any{"summary": result}}, nil
}
