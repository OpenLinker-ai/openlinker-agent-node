package modelgateway

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
)

const (
	maxBodyBytes   = 64 << 20
	maxErrorBytes  = 64 << 10
	maxParallel    = 16
	maxConnections = 64
	maxBlockedText = 200
	redacted       = "[redacted]"
)

var (
	errRedirect = errors.New("the model service answered with a redirect")
	discard     = log.New(io.Discard, "", 0)

	credentialHeaders = []string{
		"Authorization", "Proxy-Authorization", "Cookie", "X-Api-Key", "Api-Key", "X-Goog-Api-Key", "X-Goog-User-Project",
		"X-Http-Method", "X-Http-Method-Override", "X-Method-Override", "X-Real-Ip", "Via",
	}
	credentialParameters = []string{"key", "api_key", "api-key", "apikey", "access_token", "token", "oauth_token"}
	withheldHeaders      = []string{"Set-Cookie", "Alt-Svc", "Location", "Refresh"}
)

type Config struct {
	Access      acpagent.ModelAccess
	Key         string
	MaxRequests int64
	Environment []string
	Socket      string
	Port        int
}

type Outcome struct {
	Requests     int64
	KeyRefused   bool
	UsageLimited bool
	Unreachable  bool
	LimitReached bool
	Blocked      string
}

type route struct {
	method string
	path   *regexp.Regexp
}

type Gateway struct {
	config    Config
	token     string
	upstream  *url.URL
	routes    []route
	address   string
	listener  *boundedListener
	server    *http.Server
	proxy     *httputil.ReverseProxy
	transport *http.Transport
	slots     chan struct{}
	accepted  atomic.Int64

	mu      sync.Mutex
	outcome Outcome
}

func CheckKey(key string) error {
	if key == "" || strings.ContainsFunc(key, func(char rune) bool { return char <= ' ' || char >= 0x7f }) {
		return errors.New("the model key must be one line without spaces")
	}
	return nil
}

func Open(config Config) (*Gateway, error) {
	if err := CheckKey(config.Key); err != nil {
		return nil, err
	}
	upstream, err := acpagent.ParseUpstream(config.Access.Upstream)
	if err != nil {
		return nil, fmt.Errorf("the model service address %w", err)
	}
	transport, err := newTransport(config.Environment)
	if err != nil {
		return nil, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	gateway := &Gateway{config: config, token: hex.EncodeToString(secret), upstream: upstream, transport: transport, slots: make(chan struct{}, maxParallel)}
	for _, allowed := range config.Access.Routes {
		pattern := strings.ReplaceAll(regexp.QuoteMeta(allowed.Path), `\*`, `[A-Za-z0-9._~@-]+`)
		compiled, err := regexp.Compile("^" + pattern + "$")
		if err != nil {
			return nil, errors.New("a model route is invalid")
		}
		gateway.routes = append(gateway.routes, route{method: allowed.Method, path: compiled})
	}
	gateway.proxy = &httputil.ReverseProxy{
		Rewrite: gateway.rewrite, Transport: transport, FlushInterval: -1, ErrorLog: discard,
		ModifyResponse: gateway.inspect, ErrorHandler: gateway.fail,
	}
	if err := gateway.listen(); err != nil {
		return nil, err
	}
	gateway.server = &http.Server{Handler: gateway, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 64 << 10, ErrorLog: discard}
	go func() { _ = gateway.server.Serve(gateway.listener) }()
	return gateway, nil
}

func (gateway *Gateway) listen() error {
	network, address, port := "tcp4", "127.0.0.1:0", gateway.config.Port
	if gateway.config.Socket != "" {
		if port <= 0 || port > 65535 {
			return errors.New("a model socket needs the port the agent will use")
		}
		network, address = "unix", gateway.config.Socket
	}
	listener, err := net.Listen(network, address)
	if err != nil {
		return errors.New("the model gateway cannot listen on this computer")
	}
	if socket, private := listener.(*net.UnixListener); private {
		socket.SetUnlinkOnClose(false)
		if err := os.Chmod(gateway.config.Socket, 0o600); err != nil {
			_ = listener.Close()
			return errors.New("the model gateway socket cannot be protected")
		}
	} else {
		port = listener.Addr().(*net.TCPAddr).Port
	}
	gateway.listener = &boundedListener{Listener: listener, slots: make(chan struct{}, maxConnections), closed: make(chan struct{}), active: &gateway.accepted}
	gateway.address = fmt.Sprintf("http://127.0.0.1:%d%s", port, gateway.upstream.Path)
	gateway.config.Port = port
	return nil
}

func (gateway *Gateway) URL() string   { return gateway.address }
func (gateway *Gateway) Port() int     { return gateway.config.Port }
func (gateway *Gateway) Token() string { return gateway.token }

func (gateway *Gateway) Outcome() Outcome {
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	return gateway.outcome
}

func (gateway *Gateway) Close() {
	_ = gateway.server.Close()
	_ = gateway.listener.Close()
	gateway.transport.CloseIdleConnections()
}

func (gateway *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case !gateway.authorized(r):
		answer(w, http.StatusUnauthorized, "This key is not valid for the current order.")
		return
	case !gateway.allowed(r):
		gateway.record(Outcome{Blocked: gateway.describe(r)})
		answer(w, http.StatusForbidden, "This request is not part of the agent's model access.")
		return
	case r.ContentLength > maxBodyBytes:
		answer(w, http.StatusRequestEntityTooLarge, "The model request is too large.")
		return
	}
	select {
	case gateway.slots <- struct{}{}:
		defer func() { <-gateway.slots }()
	case <-r.Context().Done():
		return
	}
	if !gateway.count() {
		answer(w, http.StatusTooManyRequests, "The model request limit of this order was reached.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	gateway.proxy.ServeHTTP(w, r)
}

func (gateway *Gateway) authorized(r *http.Request) bool {
	values := r.Header.Values(gateway.config.Access.AuthHeader)
	if len(values) != 1 {
		return false
	}
	value := values[0]
	if scheme := gateway.config.Access.AuthScheme; scheme != "" {
		given, rest, _ := strings.Cut(value, " ")
		if !strings.EqualFold(given, scheme) {
			return false
		}
		value = rest
	}
	given, wanted := sha256.Sum256([]byte(value)), sha256.Sum256([]byte(gateway.token))
	return subtle.ConstantTimeCompare(given[:], wanted[:]) == 1
}

func (gateway *Gateway) allowed(r *http.Request) bool {
	path, inside := strings.CutPrefix(r.URL.Path, gateway.upstream.Path)
	if !inside || r.URL.RawPath != "" || r.Header.Get("Upgrade") != "" {
		return false
	}
	return slices.ContainsFunc(gateway.routes, func(candidate route) bool { return candidate.method == r.Method && candidate.path.MatchString(path) })
}

func (gateway *Gateway) describe(r *http.Request) string {
	text := r.Method + " " + strings.TrimPrefix(r.URL.EscapedPath(), gateway.upstream.Path)
	return text[:min(len(text), maxBlockedText)]
}

func (gateway *Gateway) count() bool {
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if limit := gateway.config.MaxRequests; limit < 0 || limit > 0 && gateway.outcome.Requests >= limit {
		gateway.outcome.LimitReached = true
		return false
	}
	gateway.outcome.Requests++
	return true
}

func (gateway *Gateway) rewrite(request *httputil.ProxyRequest) {
	out := request.Out
	out.URL.Scheme, out.URL.Host, out.Host = gateway.upstream.Scheme, gateway.upstream.Host, gateway.upstream.Host
	out.URL.RawQuery = gateway.query(request.In.URL.RawQuery)
	for _, name := range credentialHeaders {
		out.Header.Del(name)
	}
	for name, values := range out.Header {
		if slices.ContainsFunc(values, func(value string) bool { return strings.Contains(value, gateway.token) }) {
			out.Header.Del(name)
		}
	}
	value := gateway.config.Key
	if scheme := gateway.config.Access.AuthScheme; scheme != "" {
		value = scheme + " " + value
	}
	out.Header.Set(gateway.config.Access.AuthHeader, value)
	out.Header.Set("Accept-Encoding", "identity")
}

func (gateway *Gateway) query(raw string) string {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return ""
	}
	for name, entries := range values {
		if slices.Contains(credentialParameters, strings.ToLower(name)) || slices.Contains(entries, gateway.token) {
			values.Del(name)
		}
	}
	return values.Encode()
}

func (gateway *Gateway) inspect(response *http.Response) error {
	for _, name := range withheldHeaders {
		response.Header.Del(name)
	}
	for name, values := range response.Header {
		if slices.ContainsFunc(values, func(value string) bool { return strings.Contains(value, gateway.config.Key) }) {
			response.Header.Del(name)
		}
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return errRedirect
	}
	if response.StatusCode < 400 {
		gateway.record(Outcome{})
		return nil
	}
	text := gateway.errorText(response)
	meaning := gateway.config.Access.Meaning(int64(response.StatusCode), text)
	gateway.record(Outcome{KeyRefused: meaning == acpagent.KeyRefused, UsageLimited: meaning == acpagent.UsageLimited, Unreachable: meaning == acpagent.Unavailable})
	response.Body = io.NopCloser(strings.NewReader(text))
	response.ContentLength = int64(len(text))
	response.TransferEncoding = nil
	response.Header.Set("Content-Length", fmt.Sprint(len(text)))
	return nil
}

func (gateway *Gateway) errorText(response *http.Response) string {
	defer response.Body.Close()
	if encoding := response.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		response.Header.Del("Content-Encoding")
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(response.Body, maxErrorBytes))
	text := string(raw)
	encoded, _ := json.Marshal(gateway.config.Key)
	for _, form := range []string{gateway.config.Key, url.QueryEscape(gateway.config.Key), strings.Trim(string(encoded), `"`)} {
		text = strings.ReplaceAll(text, form, redacted)
	}
	return text
}

func (gateway *Gateway) record(last Outcome) {
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	last.Requests, last.LimitReached = gateway.outcome.Requests, gateway.outcome.LimitReached
	gateway.outcome = last
}

func (gateway *Gateway) fail(w http.ResponseWriter, r *http.Request, err error) {
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		answer(w, http.StatusRequestEntityTooLarge, "The model request is too large.")
	case errors.Is(err, errRedirect):
		answer(w, http.StatusBadGateway, "The model service answered with a redirect, which is not followed.")
	default:
		if r.Context().Err() == nil {
			gateway.record(Outcome{Unreachable: true})
		}
		answer(w, http.StatusBadGateway, "The model service could not be reached.")
	}
}

func answer(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "message": message}})
}

type boundedListener struct {
	net.Listener
	slots  chan struct{}
	closed chan struct{}
	once   sync.Once
	active *atomic.Int64
}

func (listener *boundedListener) Accept() (net.Conn, error) {
	select {
	case listener.slots <- struct{}{}:
	case <-listener.closed:
		return nil, net.ErrClosed
	}
	connection, err := listener.Listener.Accept()
	if err != nil {
		<-listener.slots
		return nil, err
	}
	listener.active.Add(1)
	return &boundedConnection{Conn: connection, release: sync.OnceFunc(func() {
		listener.active.Add(-1)
		<-listener.slots
	})}, nil
}

func (listener *boundedListener) Close() error {
	var err error
	listener.once.Do(func() {
		close(listener.closed)
		err = listener.Listener.Close()
	})
	return err
}

type boundedConnection struct {
	net.Conn
	release func()
}

func (connection *boundedConnection) Close() error {
	defer connection.release()
	return connection.Conn.Close()
}
