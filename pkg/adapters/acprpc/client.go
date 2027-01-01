package acprpc

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

const (
	MaxMessageBytes   = 32 << 20
	maxQueuedMessages = 128
	maxRequestIDBytes = 256
	protocolVersion   = "2.0"

	CodeInvalidParams  = -32602
	CodeMethodNotFound = -32601
)

var (
	ErrProtocol         = errors.New("the agent broke the Agent Client Protocol")
	ErrUnexpectedAnswer = violation("it answered a request that was not waiting")
	ErrDisconnected     = errors.New("the agent stopped reading its input")
)

func violation(detail string) error { return fmt.Errorf("%w: %s", ErrProtocol, detail) }

type Error struct {
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (failure *Error) Error() string {
	return fmt.Sprintf("the agent rejected the request (code %d)", failure.Code)
}

type Handler interface {
	Notify(method string, params json.RawMessage) error
	Request(method string, params json.RawMessage, answer func(result any, failure *Error))
	HandOver(method string, put func() bool)
	Answered(method string)
}

type message struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

type call struct {
	method string
	reply  chan message
	sent   bool
}

type Client struct {
	handler Handler
	stop    func()
	slots   chan struct{}
	writes  chan message
	done    chan struct{}
	once    sync.Once
	pumps   sync.WaitGroup

	mu        sync.Mutex
	next      uint64
	pending   map[string]*call
	abandoned map[string]bool
	err       error
}

func New(in io.Writer, out io.Reader, handler Handler, stop func()) *Client {
	client := &Client{
		handler: handler, stop: stop, done: make(chan struct{}),
		slots: make(chan struct{}, maxQueuedMessages), writes: make(chan message, maxQueuedMessages),
		pending: map[string]*call{}, abandoned: map[string]bool{},
	}
	client.pumps.Go(func() { client.read(out) })
	client.pumps.Go(func() { client.write(in) })
	return client
}

func (client *Client) Done() <-chan struct{} { return client.done }

func (client *Client) Err() error {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.err
}

func (client *Client) Close() {
	client.fail(io.EOF)
	client.pumps.Wait()
}

func (client *Client) Notify(ctx context.Context, method string, params any) error {
	raw, err := encodeParams(params)
	if err != nil {
		return err
	}
	return client.send(ctx, message{Version: protocolVersion, Method: method, Params: raw})
}

func (client *Client) Call(ctx context.Context, method string, params, result any) error {
	request, err := client.Submit(ctx, method, params)
	if err != nil {
		return err
	}
	defer request.Abandon()
	return request.Wait(ctx, result)
}

type Submission struct {
	client *Client
	id     string
	reply  <-chan message
}

func (client *Client) Submit(ctx context.Context, method string, params any) (*Submission, error) {
	raw, err := encodeParams(params)
	if err != nil {
		return nil, err
	}
	id, reply, err := client.expect(method)
	if err != nil {
		return nil, err
	}
	if err := client.send(ctx, message{Version: protocolVersion, ID: json.RawMessage(id), Method: method, Params: raw}); err != nil {
		client.forget(id)
		return nil, err
	}
	return &Submission{client: client, id: id, reply: reply}, nil
}

func (request *Submission) Wait(ctx context.Context, result any) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-request.client.done:
		select {
		case reply := <-request.reply:
			return reply.decode(result)
		default:
			return request.client.Err()
		}
	case reply := <-request.reply:
		return reply.decode(result)
	}
}

func (request *Submission) Abandon() {
	client := request.client
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.pending[request.id] != nil {
		delete(client.pending, request.id)
		client.abandoned[request.id] = true
	}
}

func (reply message) decode(result any) error {
	if reply.Error != nil {
		return reply.Error
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(reply.Result, result); err != nil {
		return fmt.Errorf("%w: a response has an unexpected shape", ErrProtocol)
	}
	return nil
}

func encodeParams(params any) (json.RawMessage, error) {
	if params == nil {
		params = struct{}{}
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(params); err != nil {
		return nil, err
	}
	if encoded.Len() > MaxMessageBytes {
		return nil, errors.New("the request is too large for the agent")
	}
	return bytes.TrimSpace(encoded.Bytes()), nil
}

func (client *Client) expect(method string) (string, chan message, error) {
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.err != nil {
		return "", nil, client.err
	}
	if len(client.pending) >= maxQueuedMessages {
		return "", nil, errors.New("too many requests are waiting for the agent")
	}
	client.next++
	id := strconv.FormatUint(client.next, 10)
	response := make(chan message, 1)
	client.pending[id] = &call{method: method, reply: response}
	return id, response, nil
}

func (client *Client) forget(id string) {
	client.mu.Lock()
	defer client.mu.Unlock()
	delete(client.pending, id)
}

func (client *Client) send(ctx context.Context, value message) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-client.done:
		return client.Err()
	case client.slots <- struct{}{}:
	}
	var refusal error
	put := func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		request := client.pending[string(value.ID)]
		refusal = cmp.Or(client.err, ctx.Err())
		if refusal == nil && len(value.ID) > 0 && request == nil {
			refusal = ErrUnexpectedAnswer
		}
		if refusal != nil {
			<-client.slots
			return false
		}
		if request != nil {
			request.sent = true
		}
		client.writes <- value
		return true
	}
	if len(value.ID) == 0 {
		put()
	} else {
		client.handler.HandOver(value.Method, put)
	}
	return refusal
}

func (client *Client) fail(err error) {
	client.once.Do(func() {
		client.mu.Lock()
		client.err = err
		client.mu.Unlock()
		close(client.done)
		client.stop()
	})
}

func (client *Client) violate(detail string) { client.fail(violation(detail)) }

func (client *Client) write(in io.Writer) {
	encoder := json.NewEncoder(in)
	encoder.SetEscapeHTML(false)
	for {
		select {
		case <-client.done:
			return
		case value := <-client.writes:
			<-client.slots
			if err := encoder.Encode(value); err != nil {
				client.fail(ErrDisconnected)
				return
			}
		}
	}
}

func (client *Client) read(out io.Reader) {
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 64<<10), MaxMessageBytes+1)
	for scanner.Scan() {
		var value message
		if json.Unmarshal(scanner.Bytes(), &value) != nil {
			client.violate("its standard output contained something other than a protocol message")
			return
		}
		if !client.accept(value) {
			return
		}
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		client.violate("a message exceeded the size limit")
		return
	}
	client.fail(io.EOF)
}

func (client *Client) accept(value message) bool {
	switch {
	case value.Version != protocolVersion:
		client.violate("a message did not declare JSON-RPC 2.0")
		return false
	case value.Method == "":
		return client.settle(value)
	case len(value.ID) == 0:
		if err := client.handler.Notify(value.Method, value.Params); err != nil {
			client.fail(err)
			return false
		}
		return true
	default:
		return client.answer(value)
	}
}

func (client *Client) settle(value message) bool {
	id := string(value.ID)
	if id == "" || id == "null" || (len(value.Result) == 0) == (value.Error == nil) {
		client.violate("a response was incomplete")
		return false
	}
	client.mu.Lock()
	waiting, late := client.pending[id], client.abandoned[id]
	delete(client.pending, id)
	delete(client.abandoned, id)
	client.mu.Unlock()
	if late {
		return true
	}
	if waiting == nil || !waiting.sent {
		client.fail(ErrUnexpectedAnswer)
		return false
	}
	client.handler.Answered(waiting.method)
	waiting.reply <- value
	return true
}

func (client *Client) answer(value message) bool {
	if len(value.ID) > maxRequestIDBytes || value.ID[0] != '"' && value.ID[0] != '-' && (value.ID[0] < '0' || value.ID[0] > '9') {
		client.violate("a request had an invalid identifier")
		return false
	}
	client.handler.Request(value.Method, value.Params, func(result any, failure *Error) {
		client.respond(message{Version: protocolVersion, ID: value.ID, Error: failure}, result)
	})
	return client.Err() == nil
}

func (client *Client) respond(reply message, result any) {
	if reply.Error == nil {
		raw, err := encodeParams(result)
		if err != nil {
			client.fail(err)
			return
		}
		reply.Result = raw
	}
	select {
	case client.slots <- struct{}{}:
		client.writes <- reply
	default:
		client.violate("it sent requests faster than it read the answers")
	}
}
