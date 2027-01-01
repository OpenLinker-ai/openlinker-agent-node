package modelgateway

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/acpagent"
)

const realKey = "real-model-key-7d1f"

type upstream struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	reply    func(http.ResponseWriter, *http.Request)
}

func newUpstream(t *testing.T, reply func(http.ResponseWriter, *http.Request)) *upstream {
	t.Helper()
	u := &upstream{reply: reply}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.requests, u.bodies = append(u.requests, r.Clone(context.Background())), append(u.bodies, string(body))
		u.mu.Unlock()
		if u.reply != nil {
			u.reply(w, r)
			return
		}
		_, _ = io.WriteString(w, "answer")
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) seen() ([]*http.Request, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]*http.Request(nil), u.requests...), append([]string(nil), u.bodies...)
}

func access(address string) acpagent.ModelAccess {
	return acpagent.ModelAccess{
		APIKeyEnv: "KEY", BaseURLEnv: "URL", Upstream: address, AuthHeader: "X-Model-Key",
		AuthErrors: []string{"API_KEY_INVALID"}, UsageErrors: []string{"credit balance"},
		Routes: []acpagent.Route{{Method: "POST", Path: "/models/*:generate"}, {Method: "GET", Path: "/models"}},
	}
}

func open(t *testing.T, config Config) *Gateway {
	t.Helper()
	if config.Key == "" {
		config.Key = realKey
	}
	gateway, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gateway.Close)
	return gateway
}

func request(t *testing.T, gateway *Gateway, method, path string, change func(*http.Request)) (*http.Response, string) {
	t.Helper()
	outgoing, err := http.NewRequestWithContext(t.Context(), method, gateway.URL()+path, strings.NewReader(`{"input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	outgoing.Header.Set("X-Model-Key", gateway.Token())
	if change != nil {
		change(outgoing)
	}
	client := http.Client{Timeout: 10 * time.Second, Transport: gateway.dialer(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(outgoing)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(body)
}

func (gateway *Gateway) dialer() http.RoundTripper {
	return &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, gateway.listener.Addr().Network(), gateway.listener.Addr().String())
	}}
}

func TestTheRealKeyReplacesTheOrderToken(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, nil)
	gateway := open(t, Config{Access: access(target.URL + "/v1")})
	response, body := request(t, gateway, "POST", "/models/large-1.5:generate?alt=sse&key="+gateway.Token()+"&API_KEY=x&access_token=y", func(r *http.Request) {
		r.Header.Set("Content-Type", "application/json")
		for _, name := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Goog-Api-Key", "Api-Key", "Proxy-Authorization", "X-HTTP-Method-Override", "X-Forwarded-For", "Forwarded"} {
			r.Header.Set(name, "from-the-agent")
		}
		r.Header.Set("X-Client-Feature", "kept")
	})
	if response.StatusCode != http.StatusOK || body != "answer" {
		t.Fatalf("status %d body %q", response.StatusCode, body)
	}
	requests, bodies := target.seen()
	if len(requests) != 1 || bodies[0] != `{"input":"hello"}` {
		t.Fatalf("forwarded %d requests, bodies %v", len(requests), bodies)
	}
	got := requests[0]
	if got.URL.Path != "/v1/models/large-1.5:generate" || got.URL.RawQuery != "alt=sse" || got.Header.Get("X-Model-Key") != realKey {
		t.Fatalf("forwarded %s with %v", got.URL, got.Header)
	}
	if got.Host != strings.TrimPrefix(target.URL, "http://") || got.Header.Get("Content-Type") != "application/json" || got.Header.Get("X-Client-Feature") != "kept" {
		t.Fatalf("host %q headers %v", got.Host, got.Header)
	}
	for name, values := range got.Header {
		if joined := strings.Join(values, " "); strings.Contains(joined, gateway.Token()) || strings.Contains(joined, "from-the-agent") {
			t.Errorf("header %s was forwarded: %s", name, joined)
		}
	}
	if gateway.Token() == "" || strings.Contains(gateway.URL(), realKey) || !strings.HasSuffix(gateway.URL(), "/v1") {
		t.Fatalf("address %s", gateway.URL())
	}
}

func TestSchemesAreAppliedToBothSides(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, nil)
	model := access(target.URL)
	model.AuthHeader, model.AuthScheme = "Authorization", "Bearer"
	gateway := open(t, Config{Access: model})
	for value, status := range map[string]int{"Bearer " + gateway.Token(): 200, "bearer " + gateway.Token(): 200, gateway.Token(): 401, "Basic " + gateway.Token(): 401, "Bearer ": 401} {
		response, _ := request(t, gateway, "GET", "/models", func(r *http.Request) { r.Header.Set("Authorization", value) })
		if response.StatusCode != status {
			t.Errorf("%q: status %d, want %d", strings.ReplaceAll(value, gateway.Token(), "TOKEN"), response.StatusCode, status)
		}
	}
	requests, _ := target.seen()
	for _, got := range requests {
		if got.Header.Get("Authorization") != "Bearer "+realKey {
			t.Fatalf("authorization %q", got.Header.Get("Authorization"))
		}
	}
}

func TestOnlyTheOrderTokenIsAccepted(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, nil)
	first, second := open(t, Config{Access: access(target.URL)}), open(t, Config{Access: access(target.URL)})
	if first.Token() == second.Token() || len(first.Token()) < 32 {
		t.Fatal("tokens are not unique")
	}
	for name, change := range map[string]func(*http.Request){
		"missing":       func(r *http.Request) { r.Header.Del("X-Model-Key") },
		"another order": func(r *http.Request) { r.Header.Set("X-Model-Key", second.Token()) },
		"shortened":     func(r *http.Request) { r.Header.Set("X-Model-Key", first.Token()[:20]) },
		"repeated":      func(r *http.Request) { r.Header.Add("X-Model-Key", first.Token()) },
		"wrong header": func(r *http.Request) {
			r.Header.Del("X-Model-Key")
			r.Header.Set("Authorization", "Bearer "+first.Token())
		},
	} {
		if response, _ := request(t, first, "GET", "/models", change); response.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, response.StatusCode)
		}
	}
	if requests, _ := target.seen(); len(requests) != 0 {
		t.Fatalf("%d requests were forwarded", len(requests))
	}
}

func TestOnlyListedModelRequestsAreForwarded(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, nil)
	gateway := open(t, Config{Access: access(target.URL + "/v1")})
	origin := strings.TrimSuffix(gateway.URL(), "/v1")
	for _, target := range []string{
		"POST /v1/models", "DELETE /v1/models", "GET /v1/models/", "GET /v1/files", "GET /models", "POST /v1/models/a/b:generate", "POST /v1/models/:generate",
		"POST /v1/models/a:generate/keys", "POST /v1/models/a:delete:generate", "POST /v1/models/../files:generate", "POST /v1//models/a:generate", "POST /v1/models/a%2Fb:generate",
		"POST /v1/models/%2e%2e:generate", "GET /v2/models", "OPTIONS /v1/models", "HEAD /v1/models", "PUT /v1/models/a:generate",
	} {
		method, path, _ := strings.Cut(target, " ")
		connection, err := net.Dial("tcp", strings.TrimPrefix(origin, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(connection, method+" "+path+" HTTP/1.1\r\nHost: gateway\r\nX-Model-Key: "+gateway.Token()+"\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
		line, _ := bufio.NewReader(connection).ReadString('\n')
		_ = connection.Close()
		if !strings.Contains(line, " 403 ") {
			t.Errorf("%s: %s", target, strings.TrimSpace(line))
		}
	}
	if requests, _ := target.seen(); len(requests) != 0 {
		t.Fatalf("forwarded %s", requests[0].URL)
	}
	if response, _ := request(t, gateway, "GET", "/models", func(r *http.Request) { r.Header.Set("Upgrade", "websocket"); r.Header.Set("Connection", "Upgrade") }); response.StatusCode != http.StatusForbidden {
		t.Fatalf("an upgrade got %d", response.StatusCode)
	}
}

func TestRedirectsAreNeitherFollowedNorRelayed(t *testing.T) {
	t.Parallel()
	other := newUpstream(t, nil)
	target := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/collect", http.StatusTemporaryRedirect)
	})
	gateway := open(t, Config{Access: access(target.URL)})
	response, body := request(t, gateway, "GET", "/models", nil)
	if response.StatusCode != http.StatusBadGateway || response.Header.Get("Location") != "" || strings.Contains(body, other.URL) {
		t.Fatalf("status %d location %q body %q", response.StatusCode, response.Header.Get("Location"), body)
	}
	if requests, _ := other.seen(); len(requests) != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestAnswersAreStreamedAndCancelled(t *testing.T) {
	t.Parallel()
	ended := make(chan struct{})
	target := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(ended)
	})
	gateway := open(t, Config{Access: access(target.URL)})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	outgoing, _ := http.NewRequestWithContext(ctx, "GET", gateway.URL()+"/models", nil)
	outgoing.Header.Set("X-Model-Key", gateway.Token())
	response, err := http.DefaultClient.Do(outgoing)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	line, err := bufio.NewReader(response.Body).ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("first line %q, error %v", line, err)
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the model request kept running after the agent stopped listening")
	}
}

func TestClosingRevokesTheToken(t *testing.T) {
	t.Parallel()
	started, ended := make(chan struct{}), make(chan struct{})
	target := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(ended)
	})
	gateway := open(t, Config{Access: access(target.URL)})
	outgoing, _ := http.NewRequestWithContext(t.Context(), "GET", gateway.URL()+"/models", nil)
	outgoing.Header.Set("X-Model-Key", gateway.Token())
	response, err := http.DefaultClient.Do(outgoing)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	<-started
	gateway.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("a model request outlived the order")
	}
	if _, err := http.DefaultClient.Do(outgoing.Clone(t.Context())); err == nil {
		t.Fatal("the gateway still accepts requests")
	}
	gateway.Close()
}

func TestLimits(t *testing.T) {
	t.Parallel()
	t.Run("requests per order", func(t *testing.T) {
		t.Parallel()
		target := newUpstream(t, nil)
		gateway := open(t, Config{Access: access(target.URL), MaxRequests: 2})
		for index, want := range []int{200, 200, 429, 429} {
			if response, _ := request(t, gateway, "GET", "/models", nil); response.StatusCode != want {
				t.Fatalf("request %d: status %d", index, response.StatusCode)
			}
		}
		if requests, _ := target.seen(); len(requests) != 2 {
			t.Fatalf("forwarded %d", len(requests))
		}
		if outcome := gateway.Outcome(); !outcome.LimitReached || outcome.UsageLimited {
			t.Fatalf("outcome %+v", outcome)
		}
	})
	t.Run("request size", func(t *testing.T) {
		t.Parallel()
		target := newUpstream(t, nil)
		gateway := open(t, Config{Access: access(target.URL)})
		outgoing, _ := http.NewRequestWithContext(t.Context(), "POST", gateway.URL()+"/models/a:generate", io.LimitReader(zeros{}, maxBodyBytes+1))
		outgoing.Header.Set("X-Model-Key", gateway.Token())
		response, err := http.DefaultClient.Do(outgoing)
		if err == nil {
			defer response.Body.Close()
			if response.StatusCode != http.StatusRequestEntityTooLarge {
				t.Fatalf("status %d", response.StatusCode)
			}
		}
		if outcome := gateway.Outcome(); outcome.Unreachable {
			t.Fatal("an oversized request was reported as an unreachable service")
		}
	})
	t.Run("parallel requests", func(t *testing.T) {
		t.Parallel()
		var running, highest atomic.Int64
		release := make(chan struct{})
		target := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			current := running.Add(1)
			defer running.Add(-1)
			for {
				previous := highest.Load()
				if current <= previous || highest.CompareAndSwap(previous, current) {
					break
				}
			}
			<-release
		})
		gateway := open(t, Config{Access: access(target.URL)})
		var group sync.WaitGroup
		for range maxParallel + 8 {
			group.Go(func() { request(t, gateway, "GET", "/models", nil) })
		}
		for deadline := time.Now().Add(5 * time.Second); running.Load() < maxParallel && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		close(release)
		group.Wait()
		if highest.Load() != maxParallel {
			t.Fatalf("%d requests ran together, limit %d", highest.Load(), maxParallel)
		}
	})
}

func TestAStartupCheckForwardsNothing(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, nil)
	gateway := open(t, Config{Access: access(target.URL), MaxRequests: -1})
	if response, _ := request(t, gateway, "GET", "/models", nil); response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status %d", response.StatusCode)
	}
	if requests, _ := target.seen(); len(requests) != 0 {
		t.Fatal("a request left the computer")
	}
	if outcome := gateway.Outcome(); outcome != (Outcome{LimitReached: true}) {
		t.Fatalf("outcome %+v", outcome)
	}
}

func TestARequestOutsideTheDefinitionIsNamed(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, nil)
	gateway := open(t, Config{Access: access(target.URL + "/v1")})
	request(t, gateway, "GET", "/files", func(r *http.Request) { r.Header.Set("X-Model-Key", "wrong") })
	if outcome := gateway.Outcome(); outcome != (Outcome{}) {
		t.Fatalf("a request without the order token was recorded: %+v", outcome)
	}
	request(t, gateway, "PUT", "/files/a%0Ab%22?key=secret", nil)
	if outcome := gateway.Outcome(); outcome != (Outcome{Blocked: "PUT /files/a%0Ab%22"}) {
		t.Fatalf("outcome %+v", outcome)
	}
	request(t, gateway, "GET", "/"+strings.Repeat("long", 1000), nil)
	if blocked := gateway.Outcome().Blocked; !strings.HasPrefix(blocked, "GET /longlong") || len(blocked) > 200 {
		t.Fatalf("%d characters: %.40s", len(blocked), blocked)
	}
	request(t, gateway, "GET", "/models", nil)
	if outcome := gateway.Outcome(); outcome != (Outcome{Requests: 1}) {
		t.Fatalf("after an accepted request: %+v", outcome)
	}
}

type zeros struct{}

func (zeros) Read(target []byte) (int, error) { clear(target); return len(target), nil }

func TestErrorsNeverCarryTheRealKey(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Debug", "key="+realKey)
		w.Header().Set("Set-Cookie", "session=1")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"bad key `+realKey+`"}`)
	})
	gateway := open(t, Config{Access: access(target.URL)})
	response, body := request(t, gateway, "GET", "/models", nil)
	if response.StatusCode != http.StatusBadRequest || strings.Contains(body, realKey) || !strings.Contains(body, "bad key") {
		t.Fatalf("status %d body %q", response.StatusCode, body)
	}
	if response.Header.Get("X-Debug") != "" || response.Header.Get("Set-Cookie") != "" || response.Header.Get("Retry-After") != "7" {
		t.Fatalf("headers %v", response.Header)
	}
}

func TestOutcomeDescribesTheLastAnswer(t *testing.T) {
	t.Parallel()
	var status atomic.Int64
	var text atomic.Value
	text.Store("")
	target := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = io.WriteString(w, text.Load().(string))
	})
	gateway := open(t, Config{Access: access(target.URL)})
	for _, test := range []struct {
		status int
		text   string
		want   Outcome
	}{
		{200, "ok", Outcome{Requests: 1}},
		{401, "", Outcome{Requests: 2, KeyRefused: true}},
		{403, "", Outcome{Requests: 3, KeyRefused: true}},
		{429, "", Outcome{Requests: 4, UsageLimited: true}},
		{400, `{"reason":"API_KEY_INVALID"}`, Outcome{Requests: 5, KeyRefused: true}},
		{400, "Your credit balance is too low", Outcome{Requests: 6, UsageLimited: true}},
		{400, "bad input", Outcome{Requests: 7}},
		{500, "", Outcome{Requests: 8, Unreachable: true}},
		{529, "", Outcome{Requests: 9, Unreachable: true}},
		{402, "", Outcome{Requests: 10, UsageLimited: true}},
		{404, "", Outcome{Requests: 11}},
		{200, "API_KEY_INVALID is only a word here", Outcome{Requests: 12}},
	} {
		status.Store(int64(test.status))
		text.Store(test.text)
		request(t, gateway, "GET", "/models", nil)
		if got := gateway.Outcome(); got != test.want {
			t.Fatalf("after %d %q: %+v", test.status, test.text, got)
		}
	}
}

func TestAnUnreachableServiceIsReportedWithoutItsAddress(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, nil)
	address := target.URL
	target.Close()
	gateway := open(t, Config{Access: access(address)})
	response, body := request(t, gateway, "GET", "/models", nil)
	if response.StatusCode != http.StatusBadGateway || strings.Contains(body, strings.TrimPrefix(address, "http://")) {
		t.Fatalf("status %d body %q", response.StatusCode, body)
	}
	if !gateway.Outcome().Unreachable {
		t.Fatal("outcome does not say so")
	}
}

func TestCertificatesAreVerified(t *testing.T) {
	t.Parallel()
	var reached atomic.Int64
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1); _, _ = io.WriteString(w, "secure") }))
	target.Config.ErrorLog = discard
	target.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	target.StartTLS()
	defer target.Close()
	if response, _ := request(t, open(t, Config{Access: access(target.URL)}), "GET", "/models", nil); response.StatusCode != http.StatusBadGateway || reached.Load() != 0 {
		t.Fatalf("an unknown certificate was accepted: status %d", response.StatusCode)
	}
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: target.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"} {
		if response, body := request(t, open(t, Config{Access: access(target.URL), Environment: []string{name + "=" + bundle}}), "GET", "/models", nil); response.StatusCode != http.StatusOK || body != "secure" {
			t.Fatalf("%s: status %d", name, response.StatusCode)
		}
	}
	if _, err := Open(Config{Access: access(target.URL), Key: realKey, Environment: []string{"SSL_CERT_FILE=" + bundle + ".missing"}}); err == nil {
		t.Fatal("a missing certificate file was ignored")
	}
}

func TestTheConfiguredProxyIsUsed(t *testing.T) {
	t.Parallel()
	seen := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.Method + " " + r.Host:
		default:
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	gateway := open(t, Config{Access: access("https://model.invalid"), Environment: []string{"HTTPS_PROXY=" + proxy.URL, "NO_PROXY=other.invalid"}})
	request(t, gateway, "GET", "/models", nil)
	select {
	case got := <-seen:
		if got != "CONNECT model.invalid:443" {
			t.Fatalf("proxy saw %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy was not used")
	}
}

func openOnSocket(t *testing.T) (gateway *Gateway, socket string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are used on Linux only")
	}
	directory, err := os.MkdirTemp("/tmp", "olgw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket = filepath.Join(directory, "order", "model.sock")
	if err := os.Mkdir(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	return open(t, Config{Access: access(newUpstream(t, nil).URL + "/v1"), Socket: socket, Port: 8123}), socket
}

func TestAPrivateSocketCanReplaceThePort(t *testing.T) {
	t.Parallel()
	gateway, socket := openOnSocket(t)
	if gateway.URL() != "http://127.0.0.1:8123/v1" {
		t.Fatalf("address %s", gateway.URL())
	}
	info, err := os.Stat(socket)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v error %v", info.Mode(), err)
	}
	if response, body := request(t, gateway, "GET", "/models", nil); response.StatusCode != http.StatusOK || body != "answer" {
		t.Fatalf("status %d body %q", response.StatusCode, body)
	}
	gateway.Close()
	if connection, err := net.Dial("unix", socket); err == nil {
		_ = connection.Close()
		t.Fatal("the gateway still answers")
	}
}

func TestClosingTheGatewayRemovesNothingByItsPath(t *testing.T) {
	t.Parallel()
	gateway, socket := openOnSocket(t)
	directory := filepath.Dir(socket)
	if err := errors.Join(os.Rename(directory, directory+"-moved"), os.Mkdir(directory, 0o700), os.WriteFile(socket, []byte("of somebody else"), 0o600)); err != nil {
		t.Fatal(err)
	}
	gateway.Close()
	if content, err := os.ReadFile(socket); err != nil || string(content) != "of somebody else" {
		t.Fatalf("the file of somebody else holds %q: %v", content, err)
	}
}

func TestInvalidConfigurationIsRejected(t *testing.T) {
	t.Parallel()
	for name, config := range map[string]Config{
		"no key":          {Access: access("https://model.example")},
		"multi-line key":  {Access: access("https://model.example"), Key: "a\r\nX-Other: b"},
		"plain address":   {Access: access("http://model.example"), Key: realKey},
		"invalid proxy":   {Access: access("https://model.example"), Key: realKey, Environment: []string{"HTTPS_PROXY=://"}},
		"socket, no port": {Access: access("https://model.example"), Key: realKey, Socket: "/tmp/unused.sock"},
	} {
		if gateway, err := Open(config); err == nil {
			gateway.Close()
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), realKey) {
			t.Errorf("%s: the error contains the key", name)
		}
	}
}

func TestConnectionsAreBounded(t *testing.T) {
	t.Parallel()
	gateway := open(t, Config{Access: access("https://model.example")})
	address := gateway.listener.Addr().String()
	held := []net.Conn{}
	defer func() {
		for _, connection := range held {
			_ = connection.Close()
		}
	}()
	for range maxConnections + 16 {
		connection, err := net.DialTimeout("tcp", address, 2*time.Second)
		if err != nil {
			break
		}
		held = append(held, connection)
	}
	time.Sleep(100 * time.Millisecond)
	if active := gateway.accepted.Load(); active > maxConnections {
		t.Fatalf("%d connections were accepted, limit %d", active, maxConnections)
	}
}
