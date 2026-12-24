package codexrpc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func pair(t *testing.T) (*Client, net.Conn, *json.Decoder, *json.Encoder) {
	t.Helper()
	left, right := net.Pipe()
	c := New(left, left, func() { _ = left.Close() })
	t.Cleanup(func() { _ = right.Close(); c.Close() })
	return c, right, json.NewDecoder(right), json.NewEncoder(right)
}
func TestClientHandlesServerRequestsWhileCallIsPending(t *testing.T) {
	c, _, read, write := pair(t)
	done := make(chan error, 1)
	go func() {
		var result map[string]any
		done <- c.Call(context.Background(), "turn/start", map[string]any{}, &result)
	}()
	var request Message
	if err := read.Decode(&request); err != nil {
		t.Fatal(err)
	}
	methods := []string{"item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval", "mcpServer/elicitation/request", "item/tool/requestUserInput", "item/tool/call", "account/chatgptAuthTokens/refresh", "unknown"}
	for _, method := range methods {
		if err := write.Encode(Message{ID: json.RawMessage(`"server-id"`), Method: method, Params: json.RawMessage(`{"threadId":"untrusted","secret":"private"}`)}); err != nil {
			t.Fatal(err)
		}
		var reply Message
		if err := read.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(reply)
		if string(reply.ID) != `"server-id"` || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "accept") {
			t.Fatal(string(raw))
		}
		if reply.Error == nil && len(reply.Result) == 0 {
			t.Fatal("unanswered server request")
		}
	}
	_ = write.Encode(Message{ID: request.ID, Result: json.RawMessage(`{"turn":{"id":"current"}}`)})
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("request stalled")
	}
}
func TestClientCancellationUnblocksStalledWriter(t *testing.T) {
	c, _, _, _ := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := c.Call(ctx, "turn/start", map[string]any{"prompt": strings.Repeat("x", 1<<16)}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked writer leaked")
	}
}
func TestACanceledMessageIsNeverSent(t *testing.T) {
	c, _, read, write := pair(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for range 100 {
		if err := c.Call(canceled, "turn/start", struct{}{}, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("a canceled request returned %v", err)
		}
		if err := c.Notify(canceled, "initialized", struct{}{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("a canceled notification returned %v", err)
		}
	}
	answered := make(chan error, 1)
	go func() { answered <- c.Call(t.Context(), "thread/start", struct{}{}, nil) }()
	var request Message
	if err := read.Decode(&request); err != nil || request.Method != "thread/start" {
		t.Fatalf("Codex received %+v, error %v", request, err)
	}
	if err := write.Encode(Message{ID: request.ID, Result: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
}
func TestClientBoundsInvalidAndOversizedStreams(t *testing.T) {
	for _, payload := range []string{"oops\n", `{"result":{}}` + "\n", strings.Repeat("x", MaxOutputBytes+1) + "\n"} {
		c, peer, _, _ := pair(t)
		go func() { _, _ = io.WriteString(peer, payload) }()
		select {
		case <-c.Done():
			if c.Err() == nil {
				t.Fatal("missing error")
			}
		case <-time.After(time.Second):
			t.Fatal("bad stream did not stop")
		}
	}
}
func TestGeneratedTaggedUnionsDecodeDifferentPayloadShapes(t *testing.T) {
	for _, raw := range []string{
		`{"type":"userMessage","id":"1","content":[{"type":"text","text":"input"}]}`,
		`{"type":"reasoning","id":"2","content":["reason"],"summary":[]}`,
		`{"type":"mcpToolCall","result":{"content":[{"type":"text","text":"tool result"}]},"arguments":{"text":"nested"}}`,
		`{"type":"agentMessage","id":"3","phase":"final_answer","text":"answer"}`,
	} {
		var item ThreadItem
		if err := json.Unmarshal([]byte(raw), &item); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(item)
		if err != nil || strings.Contains(string(got), "eyJ") {
			t.Fatalf("union encoded as base64: %s %v", got, err)
		}
	}
	params := ThreadStartParams{ApprovalPolicy: func() *AskForApproval { p := AskForApproval(`"never"`); return &p }()}
	raw, _ := json.Marshal(params)
	if string(raw) != `{"approvalPolicy":"never"}` {
		t.Fatal(string(raw))
	}
}

func TestClientLifetimeOutputMayExceedMessageLimit(t *testing.T) {
	c, _, read, write := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		for i := 0; i < 16; i++ {
			var request Message
			if read.Decode(&request) != nil {
				return
			}
			_ = write.Encode(Message{ID: request.ID, Result: json.RawMessage(`{"data":"` + strings.Repeat("x", 512<<10) + `"}`)})
		}
	}()
	for i := 0; i < 16; i++ { // 8 MiB total, each response within the record limit.
		if err := c.Call(ctx, "read", struct{}{}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManyMessagesAtOnceBreakNothing(t *testing.T) {
	const messages = 4000
	c, _, read, write := pair(t)
	answered := make(chan error, 1)
	go func() { answered <- c.Call(t.Context(), "turn/start", struct{}{}, nil) }()
	var request Message
	if err := read.Decode(&request); err != nil {
		t.Fatal(err)
	}
	for number := range messages {
		if err := write.Encode(Message{Method: "item/started", Params: json.RawMessage(strconv.Itoa(number))}); err != nil {
			t.Fatalf("message %d was refused: %v, %v", number, err, c.Err())
		}
	}
	if err := write.Encode(Message{ID: request.ID, Result: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err, c.Err())
	}
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
	for number := range messages {
		if event := <-c.Events(); string(event.Params) != strconv.Itoa(number) {
			t.Fatalf("message %d is %s", number, event.Params)
		}
	}
}

func messageOfSize(t *testing.T, size int) Message {
	t.Helper()
	message := Message{Method: "item/completed", Params: json.RawMessage(`""`)}
	empty, err := json.Marshal(message)
	if err != nil || len(empty) > size {
		t.Fatalf("no message has only %d bytes: %v", size, err)
	}
	message.Params = json.RawMessage(`"` + strings.Repeat("x", size-len(empty)) + `"`)
	return message
}

func TestMessagesThatWaitTakeLimitedMemory(t *testing.T) {
	const usual, large, room = 512 << 20, 64 << 10, 4
	if maxWaitingBytes != usual {
		t.Fatalf("messages that wait may take %d bytes, want %d", maxWaitingBytes, usual)
	}
	maxWaitingBytes = room * large
	t.Cleanup(func() { maxWaitingBytes = usual })
	c, _, read, write := pair(t)
	deliver := func(sizes ...int) {
		t.Helper()
		for _, size := range sizes {
			if err := write.Encode(messageOfSize(t, size)); err != nil {
				t.Fatalf("a message was refused: %v, %v", err, c.Err())
			}
		}
		answered := make(chan error, 1)
		go func() { answered <- c.Call(t.Context(), "thread/read", struct{}{}, nil) }()
		var request Message
		if err := errors.Join(read.Decode(&request), write.Encode(Message{ID: request.ID, Result: json.RawMessage(`{}`)}), <-answered); err != nil {
			t.Fatal(err)
		}
	}
	take := func(messages int) {
		for range messages {
			<-c.Events()
		}
	}
	for range 3 {
		deliver(large, large, large, large)
		take(4)
	}
	deliver(2*large, large, large)
	take(1)
	deliver(large, large)
	take(1)
	deliver(large)
	if err := write.Encode(messageOfSize(t, 100)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Done():
		if err := c.Err(); !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "notification queue") {
			t.Fatalf("Codex was ended because of %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("messages may pile up without limit")
	}
}

func TestNotificationOverflowFailsPendingCallPromptly(t *testing.T) {
	c, _, read, write := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "turn/start", struct{}{}, nil) }()
	var request Message
	if err := read.Decode(&request); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= maxWaitingEvents; i++ {
		_ = write.Encode(Message{Method: "item/started", Params: json.RawMessage(`{}`)})
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "notification queue") {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("notification backlog stalled RPC response routing")
	}
}
