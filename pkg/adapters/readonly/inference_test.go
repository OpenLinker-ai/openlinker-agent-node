package readonly

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type modelProbe struct {
	mu        sync.Mutex
	requests  [][]byte
	preflight int
	reply     string
	received  chan struct{}
}

func nextModel(t *testing.T) (*modelProbe, Config) {
	t.Helper()
	p := &modelProbe{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Openlinker-Runtime-Attachment") != "" {
			t.Error("runtime or ambient credential forwarded")
		}
		if r.Method == "GET" && r.URL.Path == "/v1/models/isolated-test" {
			p.mu.Lock()
			p.preflight++
			p.mu.Unlock()
			fmt.Fprint(w, `{"id":"isolated-test"}`)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.URL.RawQuery != "" {
			t.Error("unexpected inference route")
			w.WriteHeader(404)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 17<<20))
		if err != nil {
			t.Error("inference body missing")
		}
		p.mu.Lock()
		p.requests = append(p.requests, data)
		reply, ch := p.reply, p.received
		p.mu.Unlock()
		if ch != nil {
			close(ch)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("upstream request still active")
			}
			return
		}
		if reply != "" {
			fmt.Fprint(w, reply)
			return
		}
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"  answer\n"}}]}`)
	}))
	t.Cleanup(server.Close)
	c := Config{Fresh: true, Files: true, Child: true, Root: filepath.Join(t.TempDir(), "private"), BaseURL: server.URL + "/v1", Model: "isolated-test"}
	return p, c
}

func nextRequest() Request {
	return Request{
		Principal: "private-user", Attempt: openlinker.RuntimeAttemptIdentity{
			RunID: "run-1", AttemptID: "attempt-1", AgentID: "agent-1", NodeID: "node-1", LeaseID: "lease-1", FencingToken: 1, WorkerID: "worker-1", RuntimeSessionID: "runtime-1",
		},
		Session: &openlinker.RuntimeFreshSession{RootRef: "root-private", IsolationRef: "isolation-private", AudienceRef: "audience-private", TurnRef: "turn-private", PolicyVersion: 1},
		Input:   map[string]any{"message": " new\ninput "},
		Confirm: func(context.Context, string, string) error { return nil },
	}
}

func nextOpen(t *testing.T, c Config) *Client {
	t.Helper()
	client, err := legacyModelFixture(t.Context(), c, "node_readonly_v1")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func (p *modelProbe) calls() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.requests...)
}

func nextDigest(body []byte) string {
	d := sha256.Sum256(body)
	return hex.EncodeToString(d[:])
}

func nextReceiptFiles(t *testing.T, c Config) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(c.Root, "receipts", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestNextFreshSessionActualBoundary(t *testing.T) {
	p, c := nextModel(t)
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("OPENLINKER_AGENT_TOKEN", "private-marker")
	t.Setenv("OPENLINKER_DELEGATION_SOCKET", "old-mcp")
	for _, name := range []string{"history", "cache", "memory", "private-attachment", "session-map"} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(c.Root), name), []byte("OLD-PRIVATE"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	client := nextOpen(t, c)
	var fingerprints []string
	r := nextRequest()
	r.Confirm = func(ctx context.Context, token, channel string) error {
		if channel != "node_readonly_v1" || len(token) != 64 || strings.ToLower(token) != token {
			t.Error("incorrect startup proof")
		}
		if _, err := hex.DecodeString(token); err != nil {
			t.Error("not a digest")
		}
		fingerprints = append(fingerprints, token)
		return nil
	}
	for i := range 5 {
		switch i {
		case 1:
			client = nextOpen(t, c)
			r.Session.History = []openlinker.RuntimeSessionMessage{{Role: "user", Text: "same root"}, {Role: "assistant", Text: "prior response"}}
			r.Session.TurnRef = "turn-two"
			r.Attempt.RunID = "run-2"
			r.Attempt.AttemptID = "attempt-2"
			r.Attempt.FencingToken = 2
		case 2:
			r.Session.RootRef = "other-root"
			r.Session.History = nil
		case 3:
			r.Principal = "different-user"
		case 4:
			r.Attempt.NodeID = "different-host"
		}
		result, err := client.Execute(t.Context(), r)
		if err != nil || result != "  answer\n" {
			t.Fatalf("ordinary execution %d: %v", i, err)
		}
	}
	if len(fingerprints) != 5 || fingerprints[0] != fingerprints[1] {
		t.Fatal("authorized continuation lost its proof")
	}
	seen := map[string]bool{}
	for i, v := range fingerprints {
		if i != 1 && seen[v] {
			t.Fatal("cross-root or cross-host reuse")
		}
		seen[v] = true
	}
	if len(p.calls()) != 5 {
		t.Fatal("provider calls missing")
	}
	for i, raw := range p.calls() {
		for _, forbidden := range []string{"OLD-PRIVATE", "private", "ticket", "agent-1", "runtime-1", "lease-1", "worker-1", "run-1", "old-mcp", "file_url", "tools", "memory", "session_id", "metadata", "previous_response_id", "instructions"} {
			if bytes.Contains(raw, []byte(forbidden)) {
				t.Errorf("provider received %s", forbidden)
			}
		}
		var body struct {
			Model         string
			Store, Stream *bool
			Messages      []struct {
				Role    string
				Content any
			}
		}
		if json.Unmarshal(raw, &body) != nil || body.Store == nil || *body.Store || body.Stream == nil || *body.Stream || body.Model != "isolated-test" {
			t.Fatal("model contract")
		}
		if (i == 1) != (len(body.Messages) == 3 && strings.Contains(string(raw), "prior response")) {
			t.Error("untrusted history or missing authorized history")
		}
		if i != 1 && len(body.Messages) != 1 {
			t.Fatal("ambient history")
		}
		last := body.Messages[len(body.Messages)-1]
		if last.Role != "user" || last.Content.([]any)[0].(map[string]any)["text"] != " new\ninput " {
			t.Fatal("body changed")
		}
	}
}

func TestNextFreshRejectsInvalidScope(t *testing.T) {
	p, c := nextModel(t)
	client := nextOpen(t, c)
	for i, mutate := range []func(*Request){
		func(r *Request) { r.Principal = "" },
		func(r *Request) { r.Attempt.FencingToken = 0 },
		func(r *Request) { r.Attempt.AttemptID = "" },
		func(r *Request) { r.Attempt.NodeID = "" },
		func(r *Request) { r.Attempt.AgentID = "" },
		func(r *Request) { r.Attempt.LeaseID = "" },
		func(r *Request) { r.Attempt.RuntimeSessionID = "" },
		func(r *Request) { r.Session.RootRef = "" },
		func(r *Request) { r.Session.IsolationRef = "" },
		func(r *Request) { r.Session.AudienceRef = "" },
		func(r *Request) { r.Session.TurnRef = "" },
		func(r *Request) { r.Session.PolicyVersion = -1 },
		func(r *Request) {
			r.Session.History = []openlinker.RuntimeSessionMessage{{Role: "system", Text: "secret"}}
		},
		func(r *Request) { r.Child = true },
		func(r *Request) { r.Confirm = nil },
		func(r *Request) {
			r.Confirm = func(context.Context, string, string) error { return errors.New("private raw failure") }
		},
		func(r *Request) { r.Input = map[string]any{"message": " ", "handle": "old"} },
		func(r *Request) { r.Input = map[string]any{"message": "ok", "attachments": "other"} },
		func(r *Request) { r.Input = map[string]any{"message": strings.Repeat("🙂", 4001)} },
		func(r *Request) { r.Input = map[string]any{"message": string([]byte{255, 254})} },
	} {
		r := nextRequest()
		mutate(&r)
		if _, err := client.Execute(t.Context(), r); err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("accepted invalid scope or leaked details %d: %v", i, err)
		}
	}
	if len(p.calls()) != 0 {
		t.Fatal("unauthorized model disclosure")
	}
}

func TestNextReadonlyChildNoInheritedRights(t *testing.T) {
	p, c := nextModel(t)
	c.Fresh = false
	c.Files = false
	client := nextOpen(t, c)
	r := nextRequest()
	if _, err := client.Execute(t.Context(), r); err == nil {
		t.Fatal("child capability permitted a fresh root")
	}
	r.Session = nil
	r.Child = true
	r.Confirm = func(context.Context, string, string) error { t.Fatal("used session receipt for child"); return nil }
	if got, err := client.Execute(t.Context(), r); err != nil || got != "  answer\n" {
		t.Fatal(err)
	}
	for _, key := range []string{"agent_id", "credentials", "tool", "files", "session", "profile", "approval", "delegate_batch", "metadata"} {
		r.Input = map[string]any{"message": "yes", key: "unexpected"}
		if _, err := client.Execute(t.Context(), r); err == nil {
			t.Errorf("accepted %s", key)
		}
	}
	if len(p.calls()) != 1 || bytes.Contains(p.calls()[0], []byte("private")) {
		t.Fatal("unexpected child request")
	}
}

func nextFiles(t *testing.T) (Request, [][]byte) {
	t.Helper()
	var buf bytes.Buffer
	im := image.NewRGBA(image.Rect(0, 0, 2, 2))
	im.Set(0, 0, color.RGBA{R: 99, A: 255})
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	values := [][]byte{[]byte("approved material"), []byte(strings.Repeat("a", 1<<20) + "文"), buf.Bytes(), []byte("last text")}
	r := nextRequest()
	r.Input = map[string]any{}
	for i, value := range values {
		media := "text/plain"
		if i == 2 {
			media = "image/png"
		}
		r.Session.Inputs = append(r.Session.Inputs, openlinker.RuntimeReadOnlyInput{InputRef: fmt.Sprintf("limited-ref-%d", i), Index: i, MediaType: media, SizeBytes: int64(len(value)), SHA256: nextDigest(value)})
	}
	return r, values
}

func nextFeed(ctx context.Context, r Request, values [][]byte, receive func(context.Context, openlinker.RuntimeReadOnlyInput, int64, []byte) error) error {
	for i, item := range r.Session.Inputs {
		v := values[i]
		for from := 0; from < len(v); from += 1 << 20 {
			if err := receive(ctx, item, int64(from), v[from:min(len(v), from+1<<20)]); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestNextInputsDurabilityOrderAndCleanup(t *testing.T) {
	p, c := nextModel(t)
	client := nextOpen(t, c)
	r, values := nextFiles(t)
	started := false
	r.Confirm = func(context.Context, string, string) error { started = true; return nil }
	r.Receive = func(ctx context.Context, receive func(context.Context, openlinker.RuntimeReadOnlyInput, int64, []byte) error) error {
		if !started {
			t.Fatal("received before start check")
		}
		var segments int
		return nextFeed(ctx, r, values, func(ctx context.Context, item openlinker.RuntimeReadOnlyInput, offset int64, value []byte) error {
			if len(p.calls()) != 0 {
				t.Fatal("partial input reached model")
			}
			if err := receive(ctx, item, offset, value); err != nil {
				return err
			}
			segments++
			files := nextReceiptFiles(t, c)
			if len(files) != 1 {
				t.Fatal("no durable receipt before ACK")
			}
			raw, err := os.ReadFile(files[0])
			if err != nil || !bytes.Contains(raw, []byte(nextDigest(value))) || bytes.Count(raw, []byte(`"offset"`)) != segments {
				t.Fatal("incomplete receipt")
			}
			for _, secret := range []string{"approved material", "limited-ref-", "root-private", "last text", "attempt-1", "lease-1", "private-user"} {
				if bytes.Contains(raw, []byte(secret)) {
					t.Errorf("receipt carries %s", secret)
				}
			}
			return nil
		})
	}
	if _, err := client.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if len(p.calls()) != 1 {
		t.Fatal("not exactly one provider call")
	}
	var body struct {
		Messages []struct {
			Content []struct {
				Type, Text string
				Image      struct{ URL string } `json:"image_url"`
			}
		}
	}
	if json.Unmarshal(p.calls()[0], &body) != nil || len(body.Messages) != 1 || len(body.Messages[0].Content) != 4 {
		t.Fatal("input order")
	}
	content := body.Messages[0].Content
	for i, item := range content {
		if i == 2 {
			if item.Type != "image_url" || item.Image.URL != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(values[i]) {
				t.Error("wrong actual PNG input")
			}
		} else if item.Type != "text" || item.Text != string(values[i]) {
			t.Error("wrong text bytes")
		}
	}
	if bytes.Contains(p.calls()[0], []byte("limited-ref-")) {
		t.Fatal("private origin disclosed")
	}
	verifyNextClean(t, c)
	r.Attempt.FencingToken++
	if _, err := client.Execute(t.Context(), r); err == nil || len(p.calls()) != 1 {
		t.Fatal("consumed material replayed after renew")
	}
}

func verifyNextClean(t *testing.T, c Config) {
	t.Helper()
	err := filepath.WalkDir(c.Root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Error("private files accessible")
		}
		if d.IsDir() {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(body) > 32768 || bytes.Contains(body, []byte("approved material")) || bytes.Contains(body, []byte("last text")) || bytes.Contains(body, []byte("limited-ref-")) {
			t.Error("material left on disk")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNextInputsRejectPartialAndUnconfirmed(t *testing.T) {
	p, c := nextModel(t)
	client := nextOpen(t, c)
	for i, mode := range []string{"revoked", "canceled", "unconfirmed", "reordered", "different-ref", "more-bytes", "short", "missing", "wrong-hash", "wrong-offset", "repeated", "wrong-size", "bad-type", "bad-image", "invalid-text", "extra", "opened-body", "wrong-index", "duplicate-ref", "too-large", "missing-digest", "no-reader", "no-body", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			r, v := nextFiles(t)
			r.Attempt.AttemptID = fmt.Sprintf("attempt-%d", i+1)
			r.Attempt.RunID = fmt.Sprintf("run-%d", i+1)
			items := r.Session.Inputs
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch mode {
			case "wrong-hash":
				items[0].SHA256 = strings.Repeat("a", 64)
			case "wrong-index":
				items[2].Index = 1
			case "wrong-size":
				items[0].SizeBytes = 0
			case "too-large":
				items[1].SizeBytes = 10 << 20
			case "missing-digest":
				items[1].SHA256 = ""
			case "duplicate-ref":
				items[2].InputRef = items[0].InputRef
			case "bad-type":
				items[3].MediaType = "text/html"
			case "opened-body":
				r.Input = map[string]any{"message": "old body"}
			case "no-body":
				r.Session.Inputs = items[1:]
			case "bad-image", "invalid-text":
				n := 2
				if mode == "invalid-text" {
					n = 3
				}
				v[n] = []byte{255, 128, 0}
				items[n].SizeBytes = int64(len(v[n]))
				items[n].SHA256 = nextDigest(v[n])
			case "extra":
				r.Session.Inputs = append(items, items[2])
			}
			if mode != "no-reader" {
				r.Receive = func(ctx context.Context, receive func(context.Context, openlinker.RuntimeReadOnlyInput, int64, []byte) error) error {
					if len(r.Session.Inputs) > len(v) {
						t.Fatal("invalid descriptor requested bytes")
					}
					switch mode {
					case "reordered":
						return receive(ctx, items[1], 0, v[1][:1<<20])
					case "different-ref":
						wrong := items[0]
						wrong.InputRef = "foreign"
						return receive(ctx, wrong, 0, v[0])
					case "more-bytes":
						return receive(ctx, items[0], 0, append(v[0], '!'))
					case "short":
						return receive(ctx, items[0], 0, v[0][:2])
					case "wrong-offset":
						return receive(ctx, items[0], 1, v[0])
					case "missing":
						return nil
					case "revoked", "repeated", "incomplete":
						if err := receive(ctx, items[0], 0, v[0]); err != nil {
							return err
						}
						if mode == "incomplete" {
							return nil
						}
						if mode == "repeated" {
							return receive(ctx, items[0], 0, v[0])
						}
						return errors.New("private authorization")
					}
					err := nextFeed(ctx, r, v, receive)
					if mode == "canceled" {
						cancel()
					}
					if mode == "unconfirmed" {
						return errors.New("private ack uncertain")
					}
					return err
				}
			}
			if _, err := client.Execute(ctx, r); err == nil || strings.Contains(err.Error(), "private") {
				t.Errorf("fail-closed error expected: %v", err)
			}
			verifyNextClean(t, c)
		})
	}
	if len(p.calls()) != 0 {
		t.Fatal("unusable materials reached inference")
	}
}

func TestNextReadOnlyIsolationAndPreflight(t *testing.T) {
	_, c := nextModel(t)
	other := t.TempDir()
	if err := os.Chmod(other, 0755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(other, alias); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"http://example.test/v1", "file:///tmp/model", "https://user:secret@local.test/v1", "https://local.test/v1?token=bad", "https://local.test/v1#bad", "http://127.0.0.1:1/../v1", "http://127.0.0.1.attacker.test/v1", "http://localhost:1/v1"} {
		x := c
		x.BaseURL = invalid
		if err := x.Validate(); err == nil || strings.Contains(err.Error(), invalid) {
			t.Errorf("invalid endpoint was accepted or echoed")
		}
	}
	for _, root := range []string{"", "relative", other, alias} {
		x := c
		x.Root = root
		if _, err := legacyModelFixture(t.Context(), x, "node_readonly_v1"); err == nil {
			t.Errorf("unsafe evidence root accepted")
		}
	}
	var hits atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer external.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, external.URL, 307) }))
	defer redirect.Close()
	c.BaseURL = redirect.URL + "/v1"
	if _, err := legacyModelFixture(t.Context(), c, "plugin_readonly_v1"); err == nil || hits.Load() != 0 {
		t.Error("redirect followed")
	}
}

func TestNextReadOnlyRejectsToolAndAbortsOnCancellation(t *testing.T) {
	p, c := nextModel(t)
	client := nextOpen(t, c)
	r := nextRequest()
	for _, reply := range []string{
		`{"choices":[{"message":{"content":"private response","role":"assistant"},"finish_reason":"length"}]}`,
		`{"choices":[{"message":{"content":"private response","role":"assistant","tool_calls":[{}]},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"content":"private response","role":"assistant","function_call":{}},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"content":"private response","role":"user"},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"content":"private response","content":"new","role":"assistant"},"finish_reason":"stop"}]}`,
		`{"choices":[]}`,
	} {
		p.mu.Lock()
		p.reply = reply
		p.mu.Unlock()
		if got, err := client.Execute(t.Context(), r); err == nil || got != "" || strings.Contains(err.Error(), "private response") {
			t.Error("accepted incomplete or unsafe model answer")
		}
	}
	started := make(chan struct{})
	p.mu.Lock()
	p.received = started
	p.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := client.Execute(ctx, r); done <- err }()
	select {
	case <-started:
	case <-time.After(time.Second * 2):
		t.Fatal("no provider call")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, openlinker.ErrRuntimeStopUnconfirmed) {
			t.Fatal("canceled call lacked uncertain stop evidence")
		}
	case <-time.After(time.Second * 2):
		t.Fatal("consumer not stopped")
	}
}
