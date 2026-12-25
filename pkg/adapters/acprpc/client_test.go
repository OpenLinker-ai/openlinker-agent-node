package acprpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedHandler struct {
	mu        sync.Mutex
	order     []string
	meanwhile func()
	handed    func()
	failure   error
	reply     func(string, json.RawMessage) (any, *Error)
}

func (h *recordedHandler) note(event string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.order = append(h.order, event)
}

func (h *recordedHandler) Notify(method string, params json.RawMessage) error {
	h.note(method + string(params))
	return h.failure
}

func (h *recordedHandler) HandOver(method string, put func() bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.meanwhile != nil {
		h.meanwhile()
	}
	if put() {
		h.order = append(h.order, "asked:"+method)
		if h.handed != nil {
			h.handed()
		}
	}
}

func (h *recordedHandler) Answered(method string) { h.note("answered:" + method) }

func (h *recordedHandler) Request(method string, params json.RawMessage, answer func(any, *Error)) {
	if h.reply == nil {
		answer(nil, &Error{Code: CodeMethodNotFound, Message: "unsupported"})
		return
	}
	answer(h.reply(method, params))
}

func (h *recordedHandler) seen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.order...)
}

type peer struct {
	client  *Client
	handler *recordedHandler
	lines   *bufio.Scanner
	out     *io.PipeWriter
	stopped chan struct{}
}

func connect(t *testing.T, handler *recordedHandler) *peer {
	t.Helper()
	toAgent, clientIn := io.Pipe()
	clientOut, fromAgent := io.Pipe()
	stopped := make(chan struct{})
	p := &peer{handler: handler, lines: bufio.NewScanner(toAgent), out: fromAgent, stopped: stopped}
	p.lines.Buffer(nil, MaxMessageBytes+1)
	p.client = New(clientIn, clientOut, handler, func() {
		close(stopped)
		_ = clientIn.Close()
		_ = clientOut.Close()
	})
	t.Cleanup(func() {
		_ = toAgent.Close()
		_ = fromAgent.Close()
		p.client.Close()
	})
	return p
}

func (p *peer) receive(t *testing.T) map[string]any {
	t.Helper()
	if !p.lines.Scan() {
		t.Fatalf("no message: %v", p.lines.Err())
	}
	var value map[string]any
	if err := json.Unmarshal(p.lines.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	if value["jsonrpc"] != "2.0" {
		t.Fatalf("message without a protocol version: %v", value)
	}
	return value
}

func (p *peer) send(t *testing.T, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if _, err := io.WriteString(p.out, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func within(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func TestCallsReceiveTheirOwnResponses(t *testing.T) {
	p := connect(t, &recordedHandler{})
	const calls = 8
	results := make([]string, calls)
	var group sync.WaitGroup
	for index := range calls {
		group.Go(func() {
			var value struct{ Echo string }
			if err := p.client.Call(t.Context(), "echo", map[string]int{"index": index}, &value); err != nil {
				t.Error(err)
			}
			results[index] = value.Echo
		})
	}
	var replies []string
	for range calls {
		request := p.receive(t)
		index := request["params"].(map[string]any)["index"]
		replies = append([]string{fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"echo":"reply %v"}}`, request["id"], index)}, replies...)
	}
	p.send(t, replies...)
	group.Wait()
	for index, result := range results {
		if result != fmt.Sprintf("reply %d", index) {
			t.Fatalf("call %d received %q", index, result)
		}
	}
}

type encodedLast struct{ handler *recordedHandler }

func (params encodedLast) MarshalJSON() ([]byte, error) {
	params.handler.note("encoded")
	return []byte("{}"), nil
}

func TestTheHandlerHearsOfARequestRightBeforeItIsSent(t *testing.T) {
	p := connect(t, &recordedHandler{meanwhile: func() { time.Sleep(50 * time.Millisecond) }})
	sent := make(chan error, 1)
	go func() {
		request, err := p.client.Submit(t.Context(), "session/prompt", encodedLast{p.handler})
		if err == nil {
			request.Abandon()
			err = p.client.Notify(t.Context(), "session/cancel", nil)
		}
		sent <- err
	}()
	for _, method := range []string{"session/prompt", "session/cancel"} {
		if got := p.receive(t)["method"]; got != method {
			t.Fatalf("received %v instead of %s", got, method)
		}
		if got := strings.Join(p.handler.seen(), " "); got != "encoded asked:session/prompt" {
			t.Fatalf("handled %q when the agent had %s", got, method)
		}
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
}

func TestWhatFollowsARequestIsSentAfterIt(t *testing.T) {
	p := connect(t, &recordedHandler{})
	for range 200 {
		sent := make(chan error, 1)
		go func() {
			request, err := p.client.Submit(t.Context(), "session/prompt", strings.Repeat("x", 1<<10))
			if err == nil {
				request.Abandon()
				err = p.client.Notify(t.Context(), "session/cancel", nil)
			}
			sent <- err
		}()
		for _, method := range []string{"session/prompt", "session/cancel"} {
			if got := p.receive(t)["method"]; got != method {
				t.Fatalf("received %v instead of %s", got, method)
			}
		}
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
	}
}

func TestACanceledMessageIsNeverSent(t *testing.T) {
	p := connect(t, &recordedHandler{})
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for range 100 {
		if _, err := p.client.Submit(canceled, "session/prompt", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("a canceled request returned %v", err)
		}
		if err := p.client.Notify(canceled, "session/cancel", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("a canceled notification returned %v", err)
		}
	}
	go func() { _ = p.client.Call(t.Context(), "session/close", nil, nil) }()
	if got := p.receive(t); got["method"] != "session/close" {
		t.Fatalf("the agent received %v", got)
	}
	if got := strings.Join(p.handler.seen(), " "); got != "asked:session/close" {
		t.Fatalf("handled %q", got)
	}
	p.send(t, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	within(t, "the end of the connection", p.client.Done())
	if err := p.client.Err(); !errors.Is(err, ErrUnexpectedAnswer) {
		t.Fatalf("an answer to a request that was never sent: %v", err)
	}
}

func (p *peer) stillWorks(t *testing.T) {
	t.Helper()
	answered := make(chan error, 1)
	go func() { answered <- p.client.Call(t.Context(), "session/close", nil, nil) }()
	request := p.receive(t)
	if request["method"] != "session/close" {
		t.Fatalf("the agent received %v", request)
	}
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{}}`, request["id"]))
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(p.handler.seen(), " "); got != "asked:session/close answered:session/close" {
		t.Fatalf("handled %q", got)
	}
}

func TestARequestWhoseOrderEndsWhileItIsHandedOverIsNotSent(t *testing.T) {
	for name, start := range map[string]func(context.Context) (context.Context, context.CancelFunc){
		"canceled": context.WithCancel,
		"out of time": func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(parent, 2*time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := connect(t, &recordedHandler{})
			for range 2 * maxQueuedMessages {
				order, end := start(t.Context())
				p.handler.meanwhile = func() {
					if name == "canceled" {
						end()
					}
					<-order.Done()
				}
				_, err := p.client.Submit(order, "session/prompt", nil)
				end()
				if err == nil || !errors.Is(err, order.Err()) {
					t.Fatalf("a request of an order that had ended returned %v", err)
				}
			}
			p.handler.meanwhile = nil
			p.stillWorks(t)
		})
	}
}

func TestARequestIsNotHandedOverToAnAgentThatHasEnded(t *testing.T) {
	p := connect(t, &recordedHandler{})
	p.handler.meanwhile = func() {
		_ = p.out.Close()
		<-p.client.Done()
	}
	if _, err := p.client.Submit(t.Context(), "session/prompt", nil); !errors.Is(err, io.EOF) {
		t.Fatalf("a request to an agent that had ended returned %v", err)
	}
	if got := p.handler.seen(); len(got) != 0 {
		t.Fatalf("an agent that had ended was given %q", got)
	}
}

func TestARequestWhoseOrderEndsBeforeTheAgentReadsAgainIsNotSent(t *testing.T) {
	p := connect(t, &recordedHandler{})
	for index := range maxQueuedMessages + 1 {
		if err := p.client.Notify(t.Context(), "earlier", index); err != nil {
			t.Fatal(err)
		}
	}
	given := make(chan struct{})
	go func() {
		defer close(given)
		for range 2 * maxQueuedMessages {
			order, end := context.WithTimeout(t.Context(), time.Millisecond)
			_, err := p.client.Submit(order, "session/prompt", nil)
			end()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("a request nobody had room for returned %v", err)
				return
			}
		}
	}()
	within(t, "giving up", given)
	for index := range maxQueuedMessages + 1 {
		if got := p.receive(t); got["method"] != "earlier" || got["params"] != float64(index) {
			t.Fatalf("message %d is %v", index, got)
		}
	}
	p.stillWorks(t)
}

func TestAnAnswerThatArrivesBeforeItsRequestEndsTheConnection(t *testing.T) {
	early := `{"jsonrpc":"2.0","id":1,"result":{}}`
	refused := func(t *testing.T, p *peer, order context.Context) {
		t.Helper()
		if _, err := p.client.Submit(order, "session/prompt", nil); !errors.Is(err, ErrUnexpectedAnswer) {
			t.Fatalf("a request that was answered before it was sent returned %v", err)
		}
		if got := p.handler.seen(); len(got) != 0 {
			t.Fatalf("handled %q", got)
		}
	}
	t.Run("while it is handed over", func(t *testing.T) {
		p := connect(t, &recordedHandler{})
		p.handler.meanwhile = func() {
			p.send(t, early)
			select {
			case <-p.client.Done():
			case <-time.After(2 * time.Second):
			}
		}
		refused(t, p, t.Context())
	})
	t.Run("while nobody has room for it", func(t *testing.T) {
		p := connect(t, &recordedHandler{})
		for range maxQueuedMessages + 1 {
			if err := p.client.Notify(t.Context(), "earlier", nil); err != nil {
				t.Fatal(err)
			}
		}
		go func() {
			for waiting := 0; waiting == 0; time.Sleep(time.Millisecond) {
				p.client.mu.Lock()
				waiting = len(p.client.pending)
				p.client.mu.Unlock()
			}
			_, _ = io.WriteString(p.out, early+"\n")
		}()
		order, end := context.WithTimeout(t.Context(), 2*time.Second)
		defer end()
		refused(t, p, order)
	})
}

func TestARequestThatWasAnsweredBeforeItIsHandedOverIsNotSent(t *testing.T) {
	p := connect(t, &recordedHandler{})
	p.handler.meanwhile = func() {
		p.client.mu.Lock()
		defer p.client.mu.Unlock()
		clear(p.client.pending)
	}
	for range 2 * maxQueuedMessages {
		if _, err := p.client.Submit(t.Context(), "session/prompt", nil); !errors.Is(err, ErrUnexpectedAnswer) {
			t.Fatalf("a request whose answer had already been read returned %v", err)
		}
	}
	p.handler.meanwhile = nil
	p.stillWorks(t)
}

func TestAnAnswerIsAcceptedAsSoonAsItsRequestIsSent(t *testing.T) {
	p := connect(t, &recordedHandler{})
	p.handler.handed = func() {
		p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"value":7}}`, p.receive(t)["id"]))
	}
	for range 200 {
		var answer struct{ Value int }
		if err := p.client.Call(t.Context(), "session/prompt", nil, &answer); err != nil || answer.Value != 7 {
			t.Fatalf("answer %+v, error %v", answer, err)
		}
	}
	if got := strings.Join(p.handler.seen(), " "); got != strings.TrimSpace(strings.Repeat("asked:session/prompt answered:session/prompt ", 200)) {
		t.Fatalf("handled %q", got)
	}
}

func TestWaitingForAnAnswerCanBeResumed(t *testing.T) {
	p := connect(t, &recordedHandler{})
	submitted := make(chan *Submission, 1)
	go func() {
		request, err := p.client.Submit(t.Context(), "session/prompt", nil)
		if err != nil {
			t.Error(err)
		}
		submitted <- request
	}()
	id := p.receive(t)["id"]
	request := <-submitted
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := request.Wait(canceled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled wait returned %v", err)
	}
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"value":7}}`, id))
	var answer struct{ Value int }
	if err := request.Wait(t.Context(), &answer); err != nil || answer.Value != 7 {
		t.Fatalf("answer %+v, error %v", answer, err)
	}
	request.Abandon()
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"value":8}}`, id))
	within(t, "the end of the connection", p.client.Done())
	if err := p.client.Err(); !errors.Is(err, ErrUnexpectedAnswer) {
		t.Fatalf("a second answer: %v", err)
	}
}

func TestNotificationsAreHandledBeforeTheFollowingResponse(t *testing.T) {
	p := connect(t, &recordedHandler{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := p.client.Call(t.Context(), "session/prompt", nil, nil); err != nil {
			t.Error(err)
			return
		}
		if got := strings.Join(p.handler.seen(), " "); got != `asked:session/prompt session/update{"part":1} session/update{"part":2} answered:session/prompt` {
			t.Errorf("handled %q", got)
		}
	}()
	id := p.receive(t)["id"]
	p.send(t, `{"jsonrpc":"2.0","method":"session/update","params":{"part":1}}`,
		`{"jsonrpc":"2.0","method":"session/update","params":{"part":2}}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":null}`, id))
	within(t, "the call", done)
}

func TestTheHandlerHearsOfAnAnswerBeforeItHandlesLaterMessages(t *testing.T) {
	for name, reply := range map[string]string{"result": `"result":{}`, "error": `"error":{"code":-32603,"message":"broken"}`} {
		p := connect(t, &recordedHandler{reply: func(string, json.RawMessage) (any, *Error) { return struct{}{}, nil }})
		done := make(chan error, 1)
		go func() { done <- p.client.Call(t.Context(), "session/prompt", nil, nil) }()
		id := p.receive(t)["id"]
		p.send(t, `{"jsonrpc":"2.0","method":"session/update","params":{"part":1}}`+"\n"+
			fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,%s}`, id, reply)+"\n"+
			`{"jsonrpc":"2.0","method":"session/update","params":{"part":2}}`+"\n"+
			`{"jsonrpc":"2.0","id":"agent-1","method":"session/request_permission"}`)
		p.receive(t)
		if got := strings.Join(p.handler.seen(), " "); got != `asked:session/prompt session/update{"part":1} answered:session/prompt session/update{"part":2}` {
			t.Errorf("%s: handled %q", name, got)
		}
		if err := <-done; (err == nil) != (name == "result") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAgentRequestsAreAnsweredWithTheirOwnID(t *testing.T) {
	handler := &recordedHandler{reply: func(method string, params json.RawMessage) (any, *Error) {
		if method == "session/request_permission" {
			return map[string]string{"decision": "ok"}, nil
		}
		return nil, &Error{Code: CodeMethodNotFound, Message: "unsupported"}
	}}
	p := connect(t, handler)
	p.send(t, `{"jsonrpc":"2.0","id":"agent-1","method":"session/request_permission","params":{}}`, `{"jsonrpc":"2.0","id":7,"method":"terminal/create","params":{}}`)
	if reply := p.receive(t); reply["id"] != "agent-1" || reply["result"].(map[string]any)["decision"] != "ok" || reply["error"] != nil {
		t.Fatalf("permission reply %v", reply)
	}
	reply := p.receive(t)
	failure, _ := reply["error"].(map[string]any)
	if reply["id"] != float64(7) || failure["code"] != float64(CodeMethodNotFound) || reply["result"] != nil {
		t.Fatalf("unsupported reply %v", reply)
	}
}

func TestAgentErrorsKeepTheirCode(t *testing.T) {
	p := connect(t, &recordedHandler{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := p.client.Call(t.Context(), "session/new", nil, nil)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != -32000 || failure.Message != "sign in first" {
			t.Errorf("error %v", err)
		}
		if strings.Contains(err.Error(), "sign in first") {
			t.Error("the agent's own text leaked into the error string")
		}
	}()
	id := p.receive(t)["id"]
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"error":{"code":-32000,"message":"sign in first"}}`, id))
	within(t, "the call", done)
	if err := p.client.Err(); err != nil {
		t.Fatalf("an ordinary error ended the connection: %v", err)
	}
}

func TestInvalidMessagesEndTheConnection(t *testing.T) {
	long := strings.Repeat("9", 300)
	for name, line := range map[string]string{
		"log line":            "Loaded cached credentials.",
		"blank line":          "",
		"batch":               `[{"jsonrpc":"2.0","method":"session/update","params":{}}]`,
		"no version":          `{"method":"session/update","params":{}}`,
		"other version":       `{"jsonrpc":"1.0","method":"session/update","params":{}}`,
		"empty object":        `{"jsonrpc":"2.0"}`,
		"unknown response":    `{"jsonrpc":"2.0","id":99,"result":{}}`,
		"response without id": `{"jsonrpc":"2.0","result":{}}`,
		"null response id":    `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`,
		"null request id":     `{"jsonrpc":"2.0","id":null,"method":"session/request_permission"}`,
		"object request id":   `{"jsonrpc":"2.0","id":{},"method":"session/request_permission"}`,
		"huge request id":     `{"jsonrpc":"2.0","id":` + long + `,"method":"session/request_permission"}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := connect(t, &recordedHandler{})
			p.send(t, line)
			within(t, "the end of the connection", p.client.Done())
			if err := p.client.Err(); !errors.Is(err, ErrProtocol) || strings.Contains(err.Error(), "cached") || errors.Is(err, ErrUnexpectedAnswer) != (name == "unknown response") {
				t.Fatalf("error %v", err)
			}
			within(t, "stopping the agent", p.stopped)
		})
	}
}

func TestInvalidResponsesEndTheConnection(t *testing.T) {
	for name, reply := range map[string]string{
		"result and error": `{"jsonrpc":"2.0","id":%v,"result":{},"error":{"code":1,"message":"x"}}`,
		"neither":          `{"jsonrpc":"2.0","id":%v}`,
		"duplicate":        "{\"jsonrpc\":\"2.0\",\"id\":%[1]v,\"result\":{}}\n{\"jsonrpc\":\"2.0\",\"id\":%[1]v,\"result\":{}}",
	} {
		t.Run(name, func(t *testing.T) {
			p := connect(t, &recordedHandler{})
			go func() { _ = p.client.Call(t.Context(), "initialize", nil, nil) }()
			p.send(t, fmt.Sprintf(reply, p.receive(t)["id"]))
			within(t, "the end of the connection", p.client.Done())
			if err := p.client.Err(); !errors.Is(err, ErrProtocol) || errors.Is(err, ErrUnexpectedAnswer) != (name == "duplicate") {
				t.Fatalf("error %v", err)
			}
		})
	}
}

func TestOversizedMessagesEndTheConnection(t *testing.T) {
	p := connect(t, &recordedHandler{})
	go func() {
		block := strings.Repeat("x", 1<<20)
		_, _ = io.WriteString(p.out, `{"jsonrpc":"2.0","method":"session/update","params":"`)
		for range MaxMessageBytes>>20 + 1 {
			if _, err := io.WriteString(p.out, block); err != nil {
				return
			}
		}
	}()
	within(t, "the end of the connection", p.client.Done())
	if !errors.Is(p.client.Err(), ErrProtocol) {
		t.Fatalf("error %v", p.client.Err())
	}
	if err := connect(t, &recordedHandler{}).client.Call(t.Context(), "session/prompt", strings.Repeat("x", MaxMessageBytes), nil); err == nil {
		t.Fatal("sent an oversized request")
	}
}

func TestAbandonedCallsIgnoreTheirLateResponse(t *testing.T) {
	p := connect(t, &recordedHandler{})
	ctx, cancel := context.WithCancel(t.Context())
	failed := make(chan error, 1)
	go func() { failed <- p.client.Call(ctx, "session/prompt", nil, nil) }()
	id := p.receive(t)["id"]
	cancel()
	if err := <-failed; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{}}`, id))
	next := make(chan error, 1)
	go func() { next <- p.client.Call(t.Context(), "session/close", nil, nil) }()
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{}}`, p.receive(t)["id"]))
	if err := <-next; err != nil {
		t.Fatalf("a late response broke the connection: %v", err)
	}
	if got := strings.Join(p.handler.seen(), " "); got != "asked:session/prompt asked:session/close answered:session/close" {
		t.Fatalf("handled %q", got)
	}
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{}}`, id))
	within(t, "the end of the connection", p.client.Done())
}

func TestHandlerFailureEndsTheConnection(t *testing.T) {
	refused := errors.New("answer too large")
	p := connect(t, &recordedHandler{failure: refused})
	p.send(t, `{"jsonrpc":"2.0","method":"session/update","params":{}}`)
	within(t, "the end of the connection", p.client.Done())
	if !errors.Is(p.client.Err(), refused) {
		t.Fatal(p.client.Err())
	}
}

func TestAgentExitReleasesEveryCaller(t *testing.T) {
	p := connect(t, &recordedHandler{})
	failed := make(chan error, 1)
	go func() { failed <- p.client.Call(t.Context(), "session/prompt", nil, nil) }()
	p.receive(t)
	_ = p.out.Close()
	select {
	case err := <-failed:
		if !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the caller is still waiting for an agent that exited")
	}
	if err := p.client.Call(t.Context(), "session/new", nil, nil); !errors.Is(err, io.EOF) {
		t.Fatalf("a call after exit returned %v", err)
	}
	if err := p.client.Notify(t.Context(), "session/cancel", nil); !errors.Is(err, io.EOF) {
		t.Fatalf("a notification after exit returned %v", err)
	}
}

func TestUnansweredRequestsCannotPileUp(t *testing.T) {
	p := connect(t, &recordedHandler{reply: func(string, json.RawMessage) (any, *Error) { return struct{}{}, nil }})
	go func() {
		for index := range 10 * maxQueuedMessages {
			if _, err := fmt.Fprintf(p.out, `{"jsonrpc":"2.0","id":%d,"method":"session/request_permission"}`+"\n", index); err != nil {
				return
			}
		}
	}()
	within(t, "the end of the connection", p.client.Done())
	if !errors.Is(p.client.Err(), ErrProtocol) {
		t.Fatal(p.client.Err())
	}
}
